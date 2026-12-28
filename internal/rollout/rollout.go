// Package rollout runs an updateplan.Plan node by node. It owns the order of
// the steps and the rules that keep a failed update from spreading; the real
// work (Kubernetes calls, package managers, K3s) sits behind small interfaces.
//
// Rules the engine enforces:
//   - nothing changes a node before its restore point is saved (or the node was
//     explicitly accepted as "no rollback");
//   - the first failed step pauses the whole rollout, and the node stays
//     cordoned and in upgrade mode until the person resumes, skips, rolls back
//     or aborts;
//   - a server is only touched while every server is healthy;
//   - state is saved after every step so a restart resumes where it stopped.
package rollout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

// Status of a whole rollout.
type Status string

// Rollout statuses.
const (
	StatusRunning Status = "running"
	StatusPaused  Status = "paused"
	StatusDone    Status = "done"
	StatusAborted Status = "aborted"
)

// Phase is where one node is in its own sequence.
type Phase int

// Phases, in the order a node goes through them.
const (
	PhaseNew Phase = iota
	PhaseChecked
	PhaseRestorePoint
	PhaseMaintenance
	PhaseDrained
	PhasePackages
	PhaseK3s
	PhaseRebooted
	PhaseReady
	PhaseUncordoned
	PhaseVerified
	PhaseDone
)

// RestorePoint says what was saved on the node so a rollback is possible.
type RestorePoint struct {
	Ref       string    `json:"ref"`      // node-side location
	Packages  []string  `json:"packages"` // "name old->new"
	K3sBinary bool      `json:"k3s_binary"`
	Snapshot  string    `json:"snapshot,omitempty"` // datastore snapshot
	SavedAt   time.Time `json:"saved_at"`
}

// NodeState is the saved progress of one node.
type NodeState struct {
	Step           updateplan.Step `json:"step"`
	Phase          Phase           `json:"phase"`
	Restore        *RestorePoint   `json:"restore,omitempty"`
	NoRestorePoint bool            `json:"no_restore_point,omitempty"`
	Err            string          `json:"err,omitempty"`
	Skipped        bool            `json:"skipped,omitempty"`
	RolledBack     bool            `json:"rolled_back,omitempty"`
	Changed        bool            `json:"changed,omitempty"` // something was changed on the node
}

// Rollout is the whole saved run.
type Rollout struct {
	ID      string      `json:"id"`
	Status  Status      `json:"status"`
	Cluster string      `json:"cluster"`
	Nodes   []NodeState `json:"nodes"` // in plan order
	Cursor  int         `json:"cursor"`
	Message string      `json:"message,omitempty"`
}

// Store saves rollouts between steps.
type Store interface {
	Save(*Rollout) error
	Load(id string) (*Rollout, error)
}

// Cluster is the Kubernetes side.
type Cluster interface {
	Cordon(ctx context.Context, node string) error
	Uncordon(ctx context.Context, node string) error
	Drain(ctx context.Context, node string) error
	WaitReady(ctx context.Context, node string) error
	// ServersHealthy errors unless every server is Ready and etcd is healthy.
	ServersHealthy(ctx context.Context) error
}

// Node is the work done on one machine through its agent.
type Node interface {
	SaveRestorePoint(ctx context.Context, node, rolloutID string, st updateplan.Step) (*RestorePoint, error)
	UpgradePackages(ctx context.Context, node string) error
	UpgradeK3s(ctx context.Context, node string) error
	Reboot(ctx context.Context, node string) error
	WaitAgent(ctx context.Context, node string) error
	RollbackPackages(ctx context.Context, node string, rp *RestorePoint) error
	RollbackK3s(ctx context.Context, node string, rp *RestorePoint) error
}

// Maintenance holds upgrade mode so the agent watcher leaves the node alone.
type Maintenance interface {
	Start(node string) error
	End(node string) error
}

// Engine runs rollouts.
type Engine struct {
	Cluster             Cluster
	Node                Node
	Maint               Maintenance
	Store               Store
	AutoRollbackFailing bool
	Soak                time.Duration
	Sleep               func(context.Context, time.Duration) // tests replace it
	mu                  sync.Mutex
}

// ErrNeedsAnswers means the plan still has questions for the person.
var ErrNeedsAnswers = errors.New("the plan still needs answers")

// New builds a saved rollout from a plan. It refuses a plan with open asks or
// no steps.
func New(id, cluster string, p updateplan.Plan, noRestore map[string]bool) (*Rollout, error) {
	r := &Rollout{ID: id, Cluster: cluster, Status: StatusRunning}
	var asks []string
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			for _, a := range s.NeedsAsk {
				asks = append(asks, s.Node+": "+a)
			}
			r.Nodes = append(r.Nodes, NodeState{Step: s, NoRestorePoint: noRestore[s.Node]})
		}
	}
	if len(asks) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrNeedsAnswers, strings.Join(asks, "; "))
	}
	if len(r.Nodes) == 0 {
		return nil, errors.New("nothing to update")
	}
	return r, nil
}

func (e *Engine) sleep(ctx context.Context, d time.Duration) {
	if e.Sleep != nil {
		e.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Run goes on from the saved cursor until done, paused or cancelled. It is
// also how a paused rollout resumes (after the person clears the problem).
func (e *Engine) Run(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	if r.Status == StatusDone || r.Status == StatusAborted {
		return fmt.Errorf("rollout %s is %s", id, r.Status)
	}
	r.Status, r.Message = StatusRunning, ""
	for r.Cursor < len(r.Nodes) {
		ns := &r.Nodes[r.Cursor]
		if ns.Skipped || ns.RolledBack || ns.Phase == PhaseDone {
			r.Cursor++
			continue
		}
		if err := e.runNode(ctx, r, ns); err != nil {
			ns.Err = err.Error()
			r.Status = StatusPaused
			r.Message = fmt.Sprintf("%s: %v", ns.Step.Node, err)
			if e.AutoRollbackFailing && ns.Changed && ns.Restore != nil {
				if rerr := e.rollbackLocked(context.WithoutCancel(ctx), r, ns); rerr != nil {
					r.Message += "; automatic rollback failed: " + rerr.Error()
				}
			}
			return errors.Join(err, e.Store.Save(r))
		}
		ns.Err = ""
		r.Cursor++
		if err := e.Store.Save(r); err != nil {
			return err
		}
	}
	r.Status = StatusDone
	return e.Store.Save(r)
}

func (e *Engine) advance(r *Rollout, ns *NodeState, p Phase) error {
	ns.Phase = p
	return e.Store.Save(r)
}

func (e *Engine) runNode(ctx context.Context, r *Rollout, ns *NodeState) error {
	node := ns.Step.Node
	type step struct {
		to  Phase
		run func() error
	}
	steps := []step{
		{PhaseChecked, func() error { return e.Cluster.ServersHealthy(ctx) }},
		{PhaseRestorePoint, func() error {
			if ns.NoRestorePoint {
				return nil
			}
			rp, err := e.Node.SaveRestorePoint(ctx, node, r.ID, ns.Step)
			if err != nil {
				return err
			}
			ns.Restore = rp
			return nil
		}},
		{PhaseMaintenance, func() error { return e.Maint.Start(node) }},
		{PhaseDrained, func() error {
			if err := e.Cluster.Cordon(ctx, node); err != nil {
				return err
			}
			return e.Cluster.Drain(ctx, node)
		}},
		{PhasePackages, func() error {
			if !ns.Step.Packages {
				return nil
			}
			ns.Changed = true
			return e.Node.UpgradePackages(ctx, node)
		}},
		{PhaseK3s, func() error {
			if !ns.Step.K3s {
				return nil
			}
			ns.Changed = true
			return e.Node.UpgradeK3s(ctx, node)
		}},
		{PhaseRebooted, func() error {
			if !ns.Step.Reboot {
				return nil
			}
			if err := e.Node.Reboot(ctx, node); err != nil {
				return err
			}
			return e.Node.WaitAgent(ctx, node)
		}},
		{PhaseReady, func() error { return e.Cluster.WaitReady(ctx, node) }},
		{PhaseUncordoned, func() error { return e.Cluster.Uncordon(ctx, node) }},
		{PhaseVerified, func() error { return e.Cluster.ServersHealthy(ctx) }},
		{PhaseDone, func() error {
			e.sleep(ctx, e.Soak)
			if err := ctx.Err(); err != nil {
				return err
			}
			return e.Maint.End(node)
		}},
	}
	for _, s := range steps {
		if ns.Phase >= s.to {
			continue
		}
		if s.to >= PhasePackages && s.to <= PhaseRebooted && ns.Restore == nil && !ns.NoRestorePoint {
			return errors.New("refusing to change the node without a restore point")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.run(); err != nil {
			return err
		}
		if err := e.advance(r, ns, s.to); err != nil {
			return err
		}
	}
	return nil
}

// Skip leaves the paused node as it is (uncordoned, upgrade mode off) and moves on.
func (e *Engine) Skip(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ns, err := e.paused(id)
	if err != nil {
		return err
	}
	if err := e.release(ctx, ns.Step.Node); err != nil {
		return err
	}
	ns.Skipped, ns.Err = true, ""
	return e.Store.Save(r)
}

// Abort ends the rollout: the current node is released, nothing further runs.
func (e *Engine) Abort(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	if r.Status == StatusDone || r.Status == StatusAborted {
		return fmt.Errorf("rollout %s is %s", id, r.Status)
	}
	if r.Cursor < len(r.Nodes) && r.Nodes[r.Cursor].Phase >= PhaseMaintenance {
		if err := e.release(ctx, r.Nodes[r.Cursor].Step.Node); err != nil {
			return err
		}
	}
	r.Status = StatusAborted
	return e.Store.Save(r)
}

// Rollback undoes one node's changes from its restore point. The node must be
// the paused one, or one that finished earlier (newest first is up to the caller).
func (e *Engine) Rollback(ctx context.Context, id, node string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node == node {
			if err := e.rollbackLocked(ctx, r, &r.Nodes[i]); err != nil {
				return err
			}
			return e.Store.Save(r)
		}
	}
	return fmt.Errorf("node %s is not in rollout %s", node, id)
}

func (e *Engine) rollbackLocked(ctx context.Context, r *Rollout, ns *NodeState) error {
	if !ns.Changed {
		return errors.New("nothing was changed on this node")
	}
	if ns.Restore == nil {
		return errors.New("no restore point was saved for this node: it cannot be rolled back")
	}
	node := ns.Step.Node
	if err := e.Maint.Start(node); err != nil {
		return err
	}
	if err := e.Cluster.Cordon(ctx, node); err != nil {
		return err
	}
	if err := e.Cluster.Drain(ctx, node); err != nil {
		return err
	}
	if ns.Step.K3s {
		if err := e.Node.RollbackK3s(ctx, node, ns.Restore); err != nil {
			return err
		}
	}
	if ns.Step.Packages {
		if err := e.Node.RollbackPackages(ctx, node, ns.Restore); err != nil {
			return err
		}
	}
	if err := e.Cluster.WaitReady(ctx, node); err != nil {
		return err
	}
	if err := e.release(ctx, node); err != nil {
		return err
	}
	ns.RolledBack, ns.Changed, ns.Err = true, false, ""
	return nil
}

func (e *Engine) release(ctx context.Context, node string) error {
	return errors.Join(e.Cluster.Uncordon(ctx, node), e.Maint.End(node))
}

func (e *Engine) paused(id string) (*Rollout, *NodeState, error) {
	r, err := e.Store.Load(id)
	if err != nil {
		return nil, nil, err
	}
	if r.Status != StatusPaused || r.Cursor >= len(r.Nodes) {
		return nil, nil, fmt.Errorf("rollout %s is not paused", id)
	}
	return r, &r.Nodes[r.Cursor], nil
}
