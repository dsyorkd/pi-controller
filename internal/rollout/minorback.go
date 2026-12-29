package rollout

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Putting a cluster back after a minor K3s upgrade cannot be done one node at a time: the upgrade changed the shared
// datastore. Every server is stopped, the binaries are swapped back, one server restores the snapshot it took before
// its own upgrade, the other servers set their datastore aside and rejoin, and everything starts again. While it runs
// the cluster's API is down. The engine below does that in a fixed order, saves every finished step, checks every node
// before it stops the first, and stops at the first failure: it never carries on by itself, a person runs it again
// (finished steps are skipped) or cancels it while no data has been moved.

// The datastore steps an agent understands, and the engine's own step names ("<step>:<node>").
const (
	dsCheck     = "check"
	dsStop      = "stop"
	dsMoveAside = "move_aside"
	dsRestore   = "restore"
	dsStart     = "start"
	dsCancel    = "cancel"
	dsCanRejoin = "can_rejoin" // read-only: is the server set up to rejoin its cluster after its datastore is set aside
)

// Phases of a MinorBack.
const (
	MinorBackRunning   = "running"   // saved before the first node is touched; found like this after a restart = interrupted
	MinorBackFailed    = "failed"    // stopped at Err: run again or cancel
	MinorBackDone      = "done"      // the cluster is back
	MinorBackCancelled = "cancelled" // given up before any data moved; the nodes run the version they ran before
)

// MinorBack is the saved progress of a cluster-wide rollback of a minor K3s upgrade.
type MinorBack struct {
	Phase        string    `json:"phase"`
	Restore      string    `json:"restore"`       // the server that restores the snapshot
	SnapshotUnix int64     `json:"snapshot_unix"` // when that snapshot was taken, as the person confirmed it
	Done         []string  `json:"done,omitempty"`
	Err          string    `json:"err,omitempty"`
	Started      time.Time `json:"started"`
	Moved        bool      `json:"moved,omitempty"` // data was moved or restored somewhere: there is no way back by cancel
	// Servers and Workers are the nodes this rollback covers, fixed when it starts: a run that carries on uses these,
	// not whatever the cluster looks like by then.
	Servers []string `json:"servers,omitempty"`
	Workers []string `json:"workers,omitempty"`
}

// Holds says the rollback has started and not ended: its nodes belong to it, and no update or other rollback may
// touch them, also while it has failed and nobody has finished or cancelled it.
func (mb *MinorBack) Holds() bool {
	return mb != nil && (mb.Phase == MinorBackRunning || mb.Phase == MinorBackFailed)
}

// Nodes lists every node the rollback covers.
func (mb *MinorBack) Nodes() []string {
	return append(append([]string{}, mb.Servers...), mb.Workers...)
}

// DatastoreInfo is what an agent's datastore step reports about the saved restore point.
type DatastoreInfo struct {
	Version      string
	Snapshot     string
	SnapshotUnix int64
}

// Datastore runs one datastore step on a node (see the agent's RestoreDatastore).
type Datastore interface {
	Step(ctx context.Context, node, restoreID, step string) (DatastoreInfo, error)
}

// MinorBackEngine runs the cluster-wide rollback.
type MinorBackEngine struct {
	Cluster Cluster
	// ClusterFor, when set, gives the Cluster of the named cluster, so that one engine (and so one rollback at a time per
	// process) serves every cluster. Cluster is used when it is not set.
	ClusterFor func(ctx context.Context, cluster string) (Cluster, error)
	Data       Datastore
	Store      Store
	Maint      Maintenance
	// Servers lists every K3s server of the cluster, by node name.
	Servers func(ctx context.Context, cluster string) ([]string, error)
	Now     func() time.Time
	// Settle is how long the servers get, after the last one is Ready, to all answer as healthy: a server that has
	// just rejoined needs a moment before its etcd member does (default 3 minutes). Poll is the time between asks.
	Settle, Poll time.Duration
	// Release, when set, lets go of each node's pinned K3s restore point once the whole cluster is back: those points
	// belong to the upgrade that has just been undone, and nothing can use them any more.
	Release Releaser

	mu sync.Mutex
}

// ErrMinorBackBusy means a cluster rollback is in progress.
var ErrMinorBackBusy = errors.New("a cluster rollback is already in progress")

// MinorBackPlan is what a rollback would do, read-only: what the person is asked to confirm.
type MinorBackPlan struct {
	Cluster      string   `json:"cluster"`
	Restore      string   `json:"restore"`       // server that restores the snapshot
	SnapshotUnix int64    `json:"snapshot_unix"` // everything done in the cluster after this moment is lost
	Servers      []string `json:"servers"`
	Workers      []string `json:"workers"`
	Version      string   `json:"version"` // the K3s version every node goes back to
}

// MinorBackConfirm is what the person typed or accepted: the cluster's name and the snapshot time they were shown.
type MinorBackConfirm struct {
	Cluster      string
	SnapshotUnix int64
}

type mbNode struct {
	name    string
	server  bool
	ns      *NodeState
	restore string // restore point name on the node
	snap    int64
}

// cluster is what talks to the Kubernetes cluster the rollout belongs to.
func (m *MinorBackEngine) cluster(ctx context.Context, name string) (Cluster, error) {
	if m.ClusterFor != nil {
		c, err := m.ClusterFor(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("reach cluster %s: %w", name, err)
		}
		return c, nil
	}
	if m.Cluster == nil {
		return nil, errors.New("no way to reach the cluster")
	}
	return m.Cluster, nil
}

func (m *MinorBackEngine) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// participants are the nodes whose K3s the rollout changed and that still hold their restore point.
func (m *MinorBackEngine) participants(ctx context.Context, r *Rollout) (servers, workers []*mbNode, err error) {
	if r.Status != StatusDone && r.Status != StatusAborted {
		return nil, nil, fmt.Errorf("the update %s has not ended: only an ended update can be rolled back as a whole", r.ID)
	}
	all, err := m.Servers(ctx, r.Cluster)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot list the cluster's servers: %w", err)
	}
	isServer := map[string]bool{}
	for _, s := range all {
		isServer[s] = true
	}
	in := map[string]bool{}
	for i := range r.Nodes {
		ns := &r.Nodes[i]
		if !ns.Step.K3s || !ns.HoldsRestorePoint() {
			continue
		}
		if ns.Restore == nil || ns.Restore.K3sRef == "" || ns.Restore.K3sVersion == "" {
			return nil, nil, fmt.Errorf("%s has no saved K3s restore point", ns.Step.Node)
		}
		n := &mbNode{name: ns.Step.Node, server: isServer[ns.Step.Node], ns: ns, restore: ns.Restore.K3sRef}
		in[n.name] = true
		if n.server {
			servers = append(servers, n)
		} else {
			workers = append(workers, n)
		}
	}
	if len(servers) == 0 {
		return nil, nil, errors.New("no server of this update holds a K3s restore point: nothing to restore the datastore from")
	}
	for _, s := range all {
		if !in[s] {
			return nil, nil, fmt.Errorf("server %s is not part of this update or has let go of its restore point: the datastore cannot be put back while another server shares it", s)
		}
	}
	return servers, workers, nil
}

// Plan checks every node (the agents verify the saved binary and snapshot) without changing anything and says what a
// rollback would do. The server whose snapshot is the oldest restores: it was taken before any node was upgraded.
func (m *MinorBackEngine) Plan(ctx context.Context, id string) (*MinorBackPlan, error) {
	r, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	return m.plan(ctx, r)
}

func (m *MinorBackEngine) plan(ctx context.Context, r *Rollout) (*MinorBackPlan, error) {
	servers, workers, err := m.participants(ctx, r)
	if err != nil {
		return nil, err
	}
	for _, n := range append(append([]*mbNode{}, servers...), workers...) {
		info, err := m.Data.Step(ctx, n.name, n.restore, dsCheck)
		if err != nil {
			return nil, fmt.Errorf("%s cannot be rolled back: %w", n.name, err)
		}
		if info.Version != n.ns.Restore.K3sVersion {
			return nil, fmt.Errorf("%s: its restore point is for K3s %s but the update saved %s", n.name, info.Version, n.ns.Restore.K3sVersion)
		}
		n.snap = info.SnapshotUnix
	}
	for _, n := range servers {
		if n.snap == 0 {
			return nil, fmt.Errorf("%s did not say when its snapshot was taken", n.name)
		}
	}
	sort.SliceStable(servers, func(i, j int) bool { return servers[i].snap < servers[j].snap })
	// Every server but the one that restores sets its datastore aside and must come back by joining. The server that
	// started the cluster cannot: it has to be the one that restores, which it is only if it was updated first.
	for _, n := range servers[1:] {
		if _, err := m.Data.Step(ctx, n.name, n.restore, dsCanRejoin); err != nil {
			return nil, fmt.Errorf("%s cannot be rolled back with the others: %w (the server that restores is %s, the one with the oldest snapshot)", n.name, err, servers[0].name)
		}
	}
	p := &MinorBackPlan{Cluster: r.Cluster, Restore: servers[0].name, SnapshotUnix: servers[0].snap, Version: servers[0].ns.Restore.K3sVersion}
	for _, n := range servers {
		p.Servers = append(p.Servers, n.name)
	}
	for _, n := range workers {
		p.Workers = append(p.Workers, n.name)
	}
	return p, nil
}

// Run does the rollback, or carries on one that stopped. The person must have confirmed the cluster's name and the
// snapshot time from Plan. It saves progress after every step and returns at the first failure.
func (m *MinorBackEngine) Run(ctx context.Context, id string, c MinorBackConfirm) (err error) {
	if !m.mu.TryLock() {
		return ErrMinorBackBusy
	}
	defer m.mu.Unlock()
	r, err := m.Store.Load(id)
	if err != nil {
		return err
	}
	if mb := r.MinorBack; mb != nil && mb.Phase == MinorBackDone {
		return fmt.Errorf("the cluster rollback of %s already ended (%s)", id, mb.Phase)
	}
	if mb := r.MinorBack; mb != nil && mb.Phase == MinorBackCancelled {
		r.MinorBack = nil // given up before any data moved: the nodes are as before, so a new rollback starts from the beginning
	}
	var p *MinorBackPlan
	if mb := r.MinorBack; mb != nil && mb.Moved {
		// Data has moved: the saved snapshots are no longer where a check looks, and the steps that finished are
		// skipped anyway. Carry on from what was saved and confirmed.
		p = &MinorBackPlan{Cluster: r.Cluster, Restore: mb.Restore, SnapshotUnix: mb.SnapshotUnix}
	} else if p, err = m.plan(ctx, r); err != nil { // every node is checked before the first one is stopped
		return err
	}
	if c.Cluster != r.Cluster || c.SnapshotUnix != p.SnapshotUnix {
		return fmt.Errorf("not confirmed: the cluster name and the time of the snapshot (%s) must be confirmed as shown", time.Unix(p.SnapshotUnix, 0).UTC().Format(time.RFC3339))
	}
	if mb := r.MinorBack; mb != nil && mb.Restore != p.Restore {
		return fmt.Errorf("this rollback was started with %s restoring, not %s: refusing to change that half way", mb.Restore, p.Restore)
	}
	servers, workers, err := m.participants(ctx, r)
	if err != nil {
		return err
	}
	if r.MinorBack == nil {
		r.MinorBack = &MinorBack{Restore: p.Restore, SnapshotUnix: p.SnapshotUnix, Started: m.now().UTC(), Servers: names(servers), Workers: names(workers)}
	}
	mb := r.MinorBack
	if err := mb.matches(servers, workers); err != nil {
		return err
	}
	mb.Phase, mb.Err = MinorBackRunning, ""
	for _, n := range append(append([]*mbNode{}, servers...), workers...) {
		n.ns.RollbackActive = true // the node is in a rollback that has not finished
	}
	if err := m.Store.Save(r); err != nil { // a crash from here on leaves the mark; the store refuses nodes another update holds
		return err
	}
	defer func() {
		if err != nil {
			mb.Phase, mb.Err = MinorBackFailed, err.Error()
			err = errors.Join(err, m.Store.Save(r))
		}
	}()
	return m.steps(ctx, r, mb, orderNodes(servers, mb.Restore), workers)
}

func names(ns []*mbNode) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.name)
	}
	sort.Strings(out)
	return out
}

// matches refuses to carry on with nodes other than the ones the rollback started with, or without the server that
// restores: another server would restore a snapshot nobody confirmed.
func (mb *MinorBack) matches(servers, workers []*mbNode) error {
	has := false
	for _, n := range servers {
		has = has || n.name == mb.Restore
	}
	if !has {
		return fmt.Errorf("server %s, which restores the datastore in this rollback, is no longer part of it: it cannot be carried on safely", mb.Restore)
	}
	if strings.Join(names(servers), ",") != strings.Join(sorted(mb.Servers), ",") || strings.Join(names(workers), ",") != strings.Join(sorted(mb.Workers), ",") {
		return errors.New("the nodes of this cluster rollback are not the ones it started with: it cannot be carried on safely")
	}
	return nil
}

func sorted(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

// orderNodes puts the restoring server first and returns the servers.
func orderNodes(servers []*mbNode, restore string) []*mbNode {
	out := make([]*mbNode, 0, len(servers))
	for _, n := range servers {
		if n.name == restore {
			out = append([]*mbNode{n}, out...)
		} else {
			out = append(out, n)
		}
	}
	return out
}

func (m *MinorBackEngine) steps(ctx context.Context, r *Rollout, mb *MinorBack, servers, workers []*mbNode) error {
	restoring, others := servers[0], servers[1:]
	cl, err := m.cluster(ctx, r.Cluster)
	if err != nil {
		return err
	}
	do := func(n *mbNode, step string, moves bool) error {
		key := step + ":" + n.name
		for _, d := range mb.Done {
			if d == key {
				return nil
			}
		}
		if err := m.Maint.Start(n.name); err != nil { // refreshed before every step: nothing may treat the node as gone
			return fmt.Errorf("upgrade mode on %s: %w", n.name, err)
		}
		if moves { // saved before the agent is asked: from here there is no way back by cancel
			mb.Moved = true
			if err := m.Store.Save(r); err != nil {
				return err
			}
		}
		if _, err := m.Data.Step(ctx, n.name, n.restore, step); err != nil {
			return fmt.Errorf("%s on %s: %w", step, n.name, err)
		}
		mb.Done = append(mb.Done, key)
		return m.Store.Save(r)
	}
	ready := func(n *mbNode) error {
		if err := m.Maint.Start(n.name); err != nil {
			return fmt.Errorf("upgrade mode on %s: %w", n.name, err)
		}
		if err := cl.WaitReady(ctx, n.name); err != nil {
			return fmt.Errorf("waiting for %s to be Ready: %w", n.name, err)
		}
		return nil
	}
	// upgrade mode, so nothing treats a stopped node as gone
	for _, n := range append(append([]*mbNode{}, servers...), workers...) {
		if err := m.Maint.Start(n.name); err != nil {
			return fmt.Errorf("upgrade mode on %s: %w", n.name, err)
		}
	}
	for _, n := range workers {
		if err := do(n, dsStop, false); err != nil {
			return err
		}
	}
	for _, n := range append(append([]*mbNode{}, others...), restoring) {
		if err := do(n, dsStop, false); err != nil {
			return err
		}
	}
	for _, n := range others {
		if err := do(n, dsMoveAside, true); err != nil {
			return err
		}
	}
	if err := do(restoring, dsRestore, true); err != nil {
		return err
	}
	if err := do(restoring, dsStart, false); err != nil {
		return err
	}
	if err := ready(restoring); err != nil {
		return err
	}
	for _, n := range others { // one at a time, each joined and Ready before the next
		if err := do(n, dsStart, false); err != nil {
			return err
		}
		if err := ready(n); err != nil {
			return err
		}
	}
	for _, n := range workers {
		if err := do(n, dsStart, false); err != nil {
			return err
		}
		if err := ready(n); err != nil {
			return err
		}
	}
	if err := m.settled(ctx, cl); err != nil {
		return fmt.Errorf("final health check: %w", err)
	}
	var errs []error
	for _, n := range append(append([]*mbNode{}, servers...), workers...) {
		n.ns.RolledBack, n.ns.Changed, n.ns.Err, n.ns.RollbackDone, n.ns.RollbackActive = true, false, "", nil, false
		errs = append(errs, m.Maint.End(n.name))
	}
	mb.Phase, mb.Err = MinorBackDone, ""
	m.release(ctx, r)
	return errors.Join(append(errs, m.Store.Save(r))...)
}

// release lets go of every node's pinned restore point, best effort: a failure is said in the rollout's message and
// never fails a rollback that has finished.
func (m *MinorBackEngine) release(ctx context.Context, r *Rollout) {
	if m.Release == nil {
		return
	}
	for i := range r.Nodes {
		ns := &r.Nodes[i]
		if ns.Restore == nil {
			continue
		}
		if err := m.Release.ReleaseRestorePoints(context.WithoutCancel(ctx), ns.Step.Node, ns.Restore); err != nil {
			r.Message = strings.TrimSpace(r.Message + fmt.Sprintf(" The restore point on %s (%v) could not be released and stays pinned.", ns.Step.Node, err))
		}
	}
}

// settled asks until every server is healthy, for as long as Settle allows, and returns the last answer when it never is.
func (m *MinorBackEngine) settled(ctx context.Context, cl Cluster) error {
	wait, poll := m.Settle, m.Poll
	if wait == 0 {
		wait = 3 * time.Minute
	}
	if poll == 0 {
		poll = 5 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		err := cl.ServersHealthy(ctx, "")
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(poll):
		}
	}
}

// Cancel gives up a rollback that stopped before any data was moved: every node that was stopped runs the K3s it ran
// before. Once data has moved there is no way back this way, and it refuses.
func (m *MinorBackEngine) Cancel(ctx context.Context, id string) error {
	if !m.mu.TryLock() {
		return ErrMinorBackBusy
	}
	defer m.mu.Unlock()
	r, err := m.Store.Load(id)
	if err != nil {
		return err
	}
	mb := r.MinorBack
	if mb == nil {
		return errors.New("no cluster rollback was started")
	}
	if mb.Phase == MinorBackDone || mb.Phase == MinorBackCancelled {
		return fmt.Errorf("the cluster rollback already ended (%s)", mb.Phase)
	}
	if mb.Moved {
		return errors.New("data has already been moved or restored: it cannot be cancelled, run the rollback again to finish it")
	}
	servers, workers, err := m.participants(ctx, r)
	if err != nil {
		return err
	}
	cl, err := m.cluster(ctx, r.Cluster)
	if err != nil {
		return err
	}
	stopped := func(n *mbNode) bool {
		for _, d := range mb.Done {
			if d == dsStop+":"+n.name {
				return true
			}
		}
		return false
	}
	var failed []string
	for _, n := range append(servers, workers...) {
		// A node whose stop finished must come back. Any other may have been stopped by a stop that failed half way,
		// or never touched: asking is harmless, and it is checked to be Ready below either way.
		if _, err := m.Data.Step(ctx, n.name, n.restore, dsCancel); err != nil && stopped(n) {
			failed = append(failed, fmt.Sprintf("%s: %v", n.name, err))
		}
	}
	for _, n := range append(servers, workers...) {
		if err := cl.WaitReady(ctx, n.name); err != nil {
			failed = append(failed, fmt.Sprintf("%s is not Ready: %v", n.name, err))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not bring every node back, run cancel again: %s", strings.Join(failed, "; "))
	}
	mb.Phase, mb.Err = MinorBackCancelled, ""
	var errs []error
	for _, n := range append(servers, workers...) {
		n.ns.RollbackActive = false
		errs = append(errs, m.Maint.End(n.name))
	}
	return errors.Join(append(errs, m.Store.Save(r))...)
}
