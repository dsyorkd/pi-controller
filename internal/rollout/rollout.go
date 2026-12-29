// Package rollout runs an updateplan.Plan node by node. It owns the order of
// the steps and the rules that keep a failed update from spreading; the real
// work (Kubernetes calls, package managers, K3s) sits behind small interfaces.
//
// Rules the engine enforces:
//   - nothing changes a node before its restore point is saved (or the plan
//     accepted the node as "no rollback");
//   - the first failed step pauses the whole rollout, and the node stays
//     cordoned and in upgrade mode until the person resumes, skips, rolls back
//     or aborts;
//   - the other servers must be healthy before every step that changes or takes
//     down a node, also after a resume and before a rollback;
//   - what is about to change is saved BEFORE the node is touched, so a crash
//     leaves a record: a rollout found "running" after a restart comes back
//     paused, never silently repeating a step;
//   - an automatic rollback follows only the node's own health gate failing,
//     never a cancel or another failure, and never for what is marked
//     irreversible; a person's rollback of those needs an explicit confirm.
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
	StatusReady   Status = "ready" // saved, never run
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
	Ref       string   `json:"ref"`      // node-side location
	Packages  []string `json:"packages"` // "name old->new"
	K3sBinary bool     `json:"k3s_binary"`
	// K3sRef is the node-side name of the K3s restore point: the rollout's own id,
	// never reused, so a later rollout cannot find an old point under it.
	K3sRef     string    `json:"k3s_ref,omitempty"`
	K3sVersion string    `json:"k3s_version,omitempty"` // version that was running when it was saved
	Snapshot   string    `json:"snapshot,omitempty"`    // datastore snapshot
	SavedAt    time.Time `json:"saved_at"`
}

// NodeState is the saved progress of one node.
type NodeState struct {
	Step     updateplan.Step `json:"step"`
	Phase    Phase           `json:"phase"`               // last finished phase
	InFlight string          `json:"in_flight,omitempty"` // phase being run; set before the node is touched
	Restore  *RestorePoint   `json:"restore,omitempty"`
	Err      string          `json:"err,omitempty"`
	Skipped  bool            `json:"skipped,omitempty"`
	Changed  bool            `json:"changed,omitempty"` // saved BEFORE the first change is made

	RolledBack     bool     `json:"rolled_back,omitempty"`
	RollbackDone   []string `json:"rollback_done,omitempty"` // rollback steps that finished
	RollbackErr    string   `json:"rollback_err,omitempty"`
	RollbackActive bool     `json:"rollback_active,omitempty"`
	// BootBefore is the boot the node was on when its restart was about to be asked
	// for, saved before the request, so that a controller that restarts in between
	// can tell whether the node has already restarted and not ask a second time.
	BootBefore string `json:"boot_before,omitempty"`
	// Released: a person let go of this node's restore point without rolling it back.
	Released bool `json:"released,omitempty"`
}

// Settings are the choices a rollout was made with. They are saved with it, so a
// run that resumes after a restart uses the same ones.
type Settings struct {
	Scope               string   `json:"scope,omitempty"` // "security" or "all"
	TargetK3s           string   `json:"target_k3s,omitempty"`
	AllowNetboot        []string `json:"allow_netboot,omitempty"`        // nodes whose package upgrade the person confirmed
	ConfirmedMigrations []string `json:"confirmed_migrations,omitempty"` // nodes whose data-migrating packages the person confirmed
	AutoRollbackFailing bool     `json:"auto_rollback_failing,omitempty"`
	SoakSeconds         int      `json:"soak_seconds,omitempty"`
}

// Rollout is the whole saved run.
type Rollout struct {
	ID      string      `json:"id"`
	Status  Status      `json:"status"`
	Cluster string      `json:"cluster"`
	Nodes   []NodeState `json:"nodes"` // in plan order
	Cursor  int         `json:"cursor"`
	Message string      `json:"message,omitempty"`
	// Settings are what the rollout was made with.
	Settings Settings `json:"settings"`
	// MinorBack is the saved progress of putting the whole cluster back after a minor K3s upgrade.
	MinorBack *MinorBack `json:"minor_back,omitempty"`
}

// ErrNotFound is what a Store's Load returns (possibly wrapped) for a rollout it
// has no record of.
var ErrNotFound = errors.New("rollout not found")

// Store saves rollouts between steps.
type Store interface {
	Save(*Rollout) error
	// Load returns ErrNotFound for an unknown id.
	Load(id string) (*Rollout, error)
}

// Cluster is the Kubernetes side.
type Cluster interface {
	Cordon(ctx context.Context, node string) error
	Uncordon(ctx context.Context, node string) error
	Drain(ctx context.Context, node string) error
	WaitReady(ctx context.Context, node string) error
	// ServersHealthy errors unless every server other than except is Ready and
	// etcd is healthy. except is the node under change ("" = all servers).
	ServersHealthy(ctx context.Context, except string) error
}

// Node is the work done on one machine through its agent. Every call must honour
// its context: an abort cancels it.
type Node interface {
	SaveRestorePoint(ctx context.Context, node, rolloutID string, st updateplan.Step) (*RestorePoint, error)
	UpgradePackages(ctx context.Context, node string) error
	UpgradeK3s(ctx context.Context, node string) error
	Reboot(ctx context.Context, node string) error
	WaitAgent(ctx context.Context, node string) error
	RollbackPackages(ctx context.Context, node string, rp *RestorePoint) error
	RollbackK3s(ctx context.Context, node string, rp *RestorePoint) error
}

// BootTracker is optional on a Node: it lets the engine tell, after the controller
// itself restarted, whether a node has already restarted.
type BootTracker interface {
	// CurrentBoot reads the boot the node is on now; it fails when the node cannot say.
	CurrentBoot(ctx context.Context, node string) (string, error)
	// ExpectNewBoot says the node was on this boot before the restart that is being waited for.
	ExpectNewBoot(node, before string)
}

// Releaser is optional on a Node: it lets go of what the node keeps for a rollout
// (a pinned K3s restore point) once the rollout is done or aborted.
type Releaser interface {
	ReleaseRestorePoints(ctx context.Context, node string, rp *RestorePoint) error
}

// Maintenance holds upgrade mode so the agent watcher leaves the node alone.
type Maintenance interface {
	Start(node string) error
	End(node string) error
}

// Engine runs rollouts.
type Engine struct {
	Cluster Cluster
	Node    Node
	Maint   Maintenance
	Store   Store
	// AutoRollbackFailing rolls back the node whose own health gate failed.
	AutoRollbackFailing bool
	Soak                time.Duration
	Sleep               func(context.Context, time.Duration) // tests replace it
	// OnRestorePointSaved, when set, is called once a node's restore point is saved and recorded, before the node is
	// changed. The service uses it to let go of the older finished update's point for that node, so the older point
	// is never given up before the newer one exists. A failure is its own to handle; it never stops the update.
	OnRestorePointSaved func(ctx context.Context, rolloutID, node string)

	runMu  sync.Mutex // held while a rollout runs
	curMu  sync.Mutex
	cancel context.CancelFunc // of the run in progress
	// pauseAfter is a person's request to stop once the node being updated is done.
	pauseAfter bool
}

// ErrNotRunning means the rollout has no run in progress.
var ErrNotRunning = errors.New("the rollout is not running")

// ErrNeedsAnswers means the plan still has questions for the person.
var ErrNeedsAnswers = errors.New("the plan still needs answers")

// ErrBusy means a run is in progress.
var ErrBusy = errors.New("a rollout run is in progress; abort it first")

// ErrClusterRollback means a rollback of the whole cluster has started on this update and not ended.
var ErrClusterRollback = errors.New("a rollback of the whole cluster is in progress or unfinished on this update: finish or cancel it first")

// ErrNeedsConfirm means a rollback of something irreversible needs the person's yes.
var ErrNeedsConfirm = errors.New("part of this update cannot be undone from the restore point; confirm to roll back anyway")

// gateError marks a failure of the node's own health gate (it did not come back).
type gateError struct{ err error }

func (g gateError) Error() string { return g.err.Error() }
func (g gateError) Unwrap() error { return g.err }

// New builds a saved rollout from a plan. It refuses a plan with open questions
// or no steps. Which nodes go without a restore point comes from the plan.
func New(id, cluster string, p updateplan.Plan) (*Rollout, error) {
	r := &Rollout{ID: id, Cluster: cluster, Status: StatusReady}
	var asks []string
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			for _, a := range s.NeedsAsk {
				asks = append(asks, s.Node+": "+a)
			}
			r.Nodes = append(r.Nodes, NodeState{Step: s})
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

// Run goes on from the saved cursor until done, paused or cancelled. It is also
// how a paused rollout resumes. A rollout found "running" was interrupted by a
// restart: it comes back paused and the person decides (Run again) to repeat the
// step that was in flight.
func (e *Engine) Run(ctx context.Context, id string) error {
	e.runMu.Lock()
	defer e.runMu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	e.curMu.Lock()
	e.cancel = cancel
	e.curMu.Unlock()
	defer func() {
		cancel()
		e.curMu.Lock()
		e.cancel = nil
		e.curMu.Unlock()
	}()

	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	switch r.Status {
	case StatusDone, StatusAborted:
		return fmt.Errorf("rollout %s is %s", id, r.Status)
	case StatusRunning:
		return e.markInterrupted(r)
	}
	e.curMu.Lock()
	e.pauseAfter = false // a request made before this run does not apply to it
	e.curMu.Unlock()
	r.Status, r.Message = StatusRunning, ""
	if err := e.Store.Save(r); err != nil {
		return err
	}
	for r.Cursor < len(r.Nodes) {
		ns := &r.Nodes[r.Cursor]
		if ns.Skipped || ns.RolledBack || ns.Phase == PhaseDone {
			r.Cursor++
			continue
		}
		if rollbackUnfinished(ns) {
			err := fmt.Errorf("the rollback of %s failed or was interrupted half way: retry the rollback, skip the node or abort", ns.Step.Node)
			ns.Err = err.Error()
			r.Status, r.Message = StatusPaused, err.Error()
			return errors.Join(err, e.Store.Save(r))
		}
		if err := e.runNode(ctx, r, ns); err != nil {
			return e.pause(ctx, r, ns, err)
		}
		ns.Err = ""
		r.Cursor++
		if e.takePauseRequest() && r.Cursor < len(r.Nodes) {
			r.Status = StatusPaused
			r.Message = fmt.Sprintf("paused by a person after %s; resume to go on with %s", ns.Step.Node, r.Nodes[r.Cursor].Step.Node)
			return e.Store.Save(r)
		}
		if err := e.Store.Save(r); err != nil {
			return err
		}
	}
	r.Status = StatusDone
	// A finished update keeps the restore points of the nodes it changed, so a person
	// can still roll one back; a newer update of the same node, or a person, lets them go.
	e.releasePins(ctx, r, true)
	return e.Store.Save(r)
}

// Pause asks a running rollout to stop once the node it is working on is done and
// healthy. Nothing is interrupted: the node is finished, uncordoned and verified
// first, and the rollout stays paused until it is resumed, skipped on or aborted.
// It fails when no run is in progress.
func (e *Engine) Pause(id string) error {
	e.curMu.Lock()
	defer e.curMu.Unlock()
	if e.cancel == nil {
		return fmt.Errorf("%w: rollout %s is not running", ErrNotRunning, id)
	}
	e.pauseAfter = true
	return nil
}

// PauseRequested says a person asked for a pause after the current node.
func (e *Engine) PauseRequested() bool {
	e.curMu.Lock()
	defer e.curMu.Unlock()
	return e.pauseAfter
}

func (e *Engine) takePauseRequest() bool {
	e.curMu.Lock()
	defer e.curMu.Unlock()
	was := e.pauseAfter
	e.pauseAfter = false
	return was
}

// releasePins lets go of the pinned restore points once the rollout has ended.
// With keepChanged, a node that was changed and not rolled back (or whose rollback
// is unfinished) keeps its pin: it can still be rolled back, and that rollback needs
// the point. A failure is said in the rollout's message, never fails the rollout.
func (e *Engine) releasePins(ctx context.Context, r *Rollout, keepChanged bool) {
	for i := range r.Nodes {
		ns := &r.Nodes[i]
		if keepChanged && ns.HoldsRestorePoint() {
			continue
		}
		e.releaseNode(ctx, r, ns)
	}
}

// releaseNode lets go of one node's pinned restore point, best effort.
func (e *Engine) releaseNode(ctx context.Context, r *Rollout, ns *NodeState) {
	rel, ok := e.Node.(Releaser)
	if !ok || ns.Restore == nil {
		return
	}
	if err := rel.ReleaseRestorePoints(context.WithoutCancel(ctx), ns.Step.Node, ns.Restore); err != nil {
		r.Message = strings.TrimSpace(r.Message + fmt.Sprintf(" The restore point on %s (%v) could not be released and stays pinned.", ns.Step.Node, err))
	}
}

// HoldsRestorePoint says the node was changed (or a rollback on it is unfinished)
// and not rolled back: its restore point is still needed, also after an abort.
func (ns *NodeState) HoldsRestorePoint() bool {
	return (ns.Changed || rollbackUnfinished(ns)) && !ns.RolledBack && !ns.Released
}

// NeedsUpgradeMode says the node is in upgrade mode as far as the engine is
// concerned and must stay there until the person decides or the step ends: from its
// upgrade-mode phase until it is uncordoned, and while a rollback on it is unfinished.
// A skipped, rolled back or released node needs nothing more.
func (ns *NodeState) NeedsUpgradeMode() bool {
	if ns.Skipped || ns.RolledBack || ns.Released {
		return false
	}
	return (ns.Phase >= PhaseMaintenance && ns.Phase < PhaseUncordoned) || rollbackUnfinished(ns)
}

// KeepsRestorePoints says the rollout has ended (done or aborted) but a changed node
// still holds its restore point, so a rollback on it is still allowed.
func (r *Rollout) KeepsRestorePoints() bool {
	return (r.Status == StatusDone || r.Status == StatusAborted) && r.HoldsNodes()
}

// HoldsNodes says whether any node of an ended rollout still needs its restore point.
func (r *Rollout) HoldsNodes() bool {
	for i := range r.Nodes {
		if r.Nodes[i].HoldsRestorePoint() {
			return true
		}
	}
	return false
}

// rollbackUnfinished: a rollback started on this node and did not finish, so the
// node is in an unknown state and must not be updated further.
func rollbackUnfinished(ns *NodeState) bool {
	return ns.RollbackActive || ns.RollbackErr != "" || (len(ns.RollbackDone) > 0 && !ns.RolledBack)
}

func (e *Engine) markInterrupted(r *Rollout) error {
	r.Status = StatusPaused
	msg := "interrupted by a restart"
	if r.Cursor < len(r.Nodes) {
		ns := &r.Nodes[r.Cursor]
		if ns.InFlight != "" {
			msg = fmt.Sprintf("%s: interrupted during %s; run again to repeat that step", ns.Step.Node, ns.InFlight)
		}
		ns.Err = msg
	}
	r.Message = msg
	return errors.Join(errors.New(msg), e.Store.Save(r))
}

// pause saves the failure and, only for the node's own health gate failing,
// may start the automatic rollback.
func (e *Engine) pause(ctx context.Context, r *Rollout, ns *NodeState, err error) error {
	save := context.WithoutCancel(ctx)
	ns.Err = err.Error()
	r.Status = StatusPaused
	r.Message = fmt.Sprintf("%s: %v. The node stays cordoned and in upgrade mode until you resume, skip, roll back or abort.", ns.Step.Node, err)
	var ge gateError
	if ctx.Err() == nil && errors.As(err, &ge) && e.AutoRollbackFailing &&
		ns.Changed && ns.Restore != nil && !ns.Step.Irreversible {
		if rerr := e.rollbackLocked(save, r, ns); rerr != nil {
			r.Message += "; automatic rollback failed: " + rerr.Error()
		}
	}
	return errors.Join(err, e.Store.Save(r))
}

type phaseStep struct {
	to   Phase
	name string
	// changes: the step changes or takes down the node, so the other servers
	// must be healthy first.
	changes bool
	run     func() error
}

func (e *Engine) runNode(ctx context.Context, r *Rollout, ns *NodeState) error {
	node := ns.Step.Node
	steps := []phaseStep{
		{PhaseChecked, "health check", false, func() error { return e.Cluster.ServersHealthy(ctx, "") }},
		{PhaseRestorePoint, "saving the restore point", false, func() error {
			if ns.Step.NoRestorePoint {
				return nil
			}
			rp, err := e.Node.SaveRestorePoint(ctx, node, r.ID, ns.Step)
			if err != nil {
				return err
			}
			ns.Restore = rp
			return nil
		}},
		{PhaseMaintenance, "upgrade mode", false, func() error { return e.Maint.Start(node) }},
		{PhaseDrained, "drain", true, func() error {
			if err := e.Cluster.Cordon(ctx, node); err != nil {
				return err
			}
			return e.Cluster.Drain(ctx, node)
		}},
		{PhasePackages, "package upgrade", true, func() error {
			if !ns.Step.Packages {
				return nil
			}
			return e.Node.UpgradePackages(ctx, node)
		}},
		{PhaseK3s, "K3s upgrade", true, func() error {
			if !ns.Step.K3s {
				return nil
			}
			return e.Node.UpgradeK3s(ctx, node)
		}},
		{PhaseRebooted, "reboot", true, func() error {
			if !ns.Step.Reboot {
				return nil
			}
			restarted := false
			if bt, ok := e.Node.(BootTracker); ok {
				cur, err := bt.CurrentBoot(ctx, node)
				if err != nil {
					// A node that cannot say which boot it is on cannot be told from one that
					// has not restarted: it is not asked to restart again.
					return fmt.Errorf("%s: its boot could not be read, so it is not known whether it has restarted: %w", node, err)
				}
				switch {
				case ns.BootBefore == "":
					ns.BootBefore = cur
					if err := e.Store.Save(r); err != nil {
						return err
					}
				case cur != ns.BootBefore:
					restarted = true // an earlier run asked for it and the node has come back
				}
				if restarted {
					bt.ExpectNewBoot(node, ns.BootBefore)
				}
			}
			if !restarted {
				if err := e.Node.Reboot(ctx, node); err != nil {
					return err
				}
			}
			if err := e.Node.WaitAgent(ctx, node); err != nil {
				return gateError{err}
			}
			ns.BootBefore = ""
			return nil
		}},
		{PhaseReady, "waiting for Ready", false, func() error {
			if err := e.Cluster.WaitReady(ctx, node); err != nil {
				return gateError{err}
			}
			return nil
		}},
		{PhaseUncordoned, "uncordon", false, func() error { return e.Cluster.Uncordon(ctx, node) }},
		{PhaseVerified, "final health check", false, func() error { return e.Cluster.ServersHealthy(ctx, "") }},
		{PhaseDone, "soak", false, func() error {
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.to >= PhasePackages && s.to <= PhaseRebooted && ns.Restore == nil && !ns.Step.NoRestorePoint {
			return errors.New("refusing to change the node without a restore point")
		}
		if s.changes {
			// also after a resume: health is asked again before every such step
			if err := e.Cluster.ServersHealthy(ctx, node); err != nil {
				return err
			}
		}
		// Save what is about to happen BEFORE the node is touched.
		ns.InFlight = s.name
		if (s.to == PhasePackages && ns.Step.Packages) || (s.to == PhaseK3s && ns.Step.K3s) || (s.to == PhaseRebooted && ns.Step.Reboot) {
			ns.Changed = true
		}
		if err := e.Store.Save(r); err != nil {
			return err
		}
		if err := s.run(); err != nil {
			return err
		}
		ns.InFlight = ""
		ns.Phase = s.to
		if err := e.Store.Save(r); err != nil {
			return err
		}
		if s.to == PhaseRestorePoint && ns.Restore != nil && e.OnRestorePointSaved != nil {
			e.OnRestorePointSaved(ctx, r.ID, node)
		}
	}
	return nil
}

// Skip leaves the paused node as it is (uncordoned, upgrade mode off) and moves on.
func (e *Engine) Skip(ctx context.Context, id string) error {
	if !e.runMu.TryLock() {
		return ErrBusy
	}
	defer e.runMu.Unlock()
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

// Abort ends the rollout. A run in progress is cancelled first (node calls must
// honour their context), then the current node is released and nothing further runs.
func (e *Engine) Abort(ctx context.Context, id string) error {
	e.curMu.Lock()
	if e.cancel != nil {
		e.cancel()
	}
	e.curMu.Unlock()
	e.runMu.Lock()
	defer e.runMu.Unlock()
	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	if r.Status == StatusDone || r.Status == StatusAborted {
		return fmt.Errorf("rollout %s is %s", id, r.Status)
	}
	if r.Cursor < len(r.Nodes) && (r.Nodes[r.Cursor].Phase >= PhaseMaintenance || r.Nodes[r.Cursor].InFlight != "") {
		if err := e.release(ctx, r.Nodes[r.Cursor].Step.Node); err != nil {
			return err
		}
	}
	r.Status = StatusAborted
	// A rollback is still allowed after an abort: a node that was changed and not
	// rolled back keeps its pin until its rollback finishes.
	e.releasePins(ctx, r, true)
	return e.Store.Save(r)
}

// Rollback undoes one node's changes from its restore point. The node is the
// paused one, or one that finished earlier. Irreversible parts (a K3s minor
// upgrade, data-migrating packages) need confirmIrreversible.
func (e *Engine) Rollback(ctx context.Context, id, node string, confirmIrreversible bool) error {
	if !e.runMu.TryLock() {
		return ErrBusy
	}
	defer e.runMu.Unlock()
	r, err := e.Store.Load(id)
	if err != nil {
		return err
	}
	if r.MinorBack.Holds() {
		return ErrClusterRollback
	}
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node != node {
			continue
		}
		ns := &r.Nodes[i]
		if ns.Step.Irreversible && !confirmIrreversible {
			return ErrNeedsConfirm
		}
		rerr := e.rollbackLocked(ctx, r, ns)
		return errors.Join(rerr, e.Store.Save(r)) // saved also when it failed half way
	}
	return fmt.Errorf("node %s is not in rollout %s", node, id)
}

// rollbackLocked records every finished rollback step on the node, so a failed
// or half-done rollback stays visible. The node stays cordoned and in upgrade
// mode until the person decides.
func (e *Engine) rollbackLocked(ctx context.Context, r *Rollout, ns *NodeState) (err error) {
	if ns.Released {
		return errors.New("its restore point was let go of: it cannot be rolled back any more")
	}
	if !ns.Changed {
		return errors.New("nothing was changed on this node")
	}
	if ns.Restore == nil {
		return errors.New("no restore point was saved for this node: it cannot be rolled back")
	}
	node := ns.Step.Node
	ns.RollbackActive = true
	if err := e.Store.Save(r); err != nil { // a crash now leaves the mark
		return err
	}
	defer func() {
		ns.RollbackErr = ""
		if err != nil {
			ns.RollbackErr = err.Error()
		}
		ns.RollbackActive = false
	}()
	done := func(step string) { ns.RollbackDone = append(ns.RollbackDone, step) }
	has := func(step string) bool {
		for _, d := range ns.RollbackDone {
			if d == step {
				return true
			}
		}
		return false
	}
	type rstep struct {
		name string
		run  func() error
	}
	steps := []rstep{
		{"health check", func() error { return e.Cluster.ServersHealthy(ctx, node) }},
		{"upgrade mode", func() error { return e.Maint.Start(node) }},
		{"drain", func() error {
			if err := e.Cluster.Cordon(ctx, node); err != nil {
				return err
			}
			return e.Cluster.Drain(ctx, node)
		}},
	}
	if ns.Step.K3s {
		steps = append(steps, rstep{"K3s", func() error { return e.Node.RollbackK3s(ctx, node, ns.Restore) }})
	}
	if ns.Step.Packages {
		steps = append(steps, rstep{"packages", func() error { return e.Node.RollbackPackages(ctx, node, ns.Restore) }})
	}
	steps = append(steps, rstep{"ready", func() error { return e.Cluster.WaitReady(ctx, node) }})
	for _, s := range steps {
		if has(s.name) && s.name != "health check" {
			continue // a retried rollback skips what already finished
		}
		if err := s.run(); err != nil {
			return fmt.Errorf("rollback step %q failed: %w", s.name, err)
		}
		done(s.name)
		if err := e.Store.Save(r); err != nil {
			return err
		}
	}
	if err := e.release(ctx, node); err != nil {
		return err
	}
	ns.RolledBack, ns.Changed, ns.Err, ns.RollbackDone = true, false, "", nil
	e.releaseNode(ctx, r, ns) // the point has done its job
	return nil
}

func (e *Engine) release(ctx context.Context, node string) error {
	return errors.Join(e.Cluster.Uncordon(ctx, node), e.Maint.End(node))
}

// RolloutActive says whether a rollout still holds its restore points: it is
// running or paused. Done and aborted rollouts are not active. known is false when
// there is no record of the rollout or it cannot be read; the caller must then
// keep whatever it holds for the rollout rather than let it go.
func (e *Engine) RolloutActive(ctx context.Context, rolloutID string) (active, known bool) {
	if ctx.Err() != nil {
		return false, false
	}
	r, err := e.Store.Load(rolloutID)
	if err != nil || r == nil {
		return false, false
	}
	// An aborted rollout still holds the restore points of nodes that were changed
	// and not rolled back, so it is active for as long as it does.
	return r.Status == StatusRunning || r.Status == StatusPaused || r.KeepsRestorePoints(), true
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
