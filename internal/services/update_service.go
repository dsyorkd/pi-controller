package services

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

// securityOnlyReady says the agents report which updates are security updates, so a
// rollout can be limited to them. Until then only scope "all" can be started.
const securityOnlyReady = true

// UpdateService starts and steers rollouts for a person: every call names the actor,
// leaves an audit record on each node it touches, and never takes a plan from the
// caller. The plan is built again from facts read at that moment.
type UpdateService struct {
	db      *storage.Database
	planner *UpdatePlanner
	mgr     *RolloutManager
	store   *RolloutStore
	list    func(onlyActive bool) ([]*rollout.Rollout, error) // the saved updates, newest first; tests replace it
	agent   adapters.K3sAgent
	maint   rollout.Maintenance
	minor   *rollout.MinorBackEngine // the one cluster-wide rollback engine of this process; nil until EnableClusterRollback
	// minorBusy is taken when a rollback or cancel is accepted and let go when it ends, so two requests at once cannot both be accepted.
	minorBusy atomic.Bool
	log       logger.Interface

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewUpdateService creates the service. Runs it starts live until Close.
func NewUpdateService(db *storage.Database, planner *UpdatePlanner, mgr *RolloutManager, store *RolloutStore, agent adapters.K3sAgent, maint rollout.Maintenance, log logger.Interface) *UpdateService {
	ctx, cancel := context.WithCancel(context.Background())
	s := &UpdateService{db: db, planner: planner, mgr: mgr, store: store, agent: agent, maint: maint, log: log, ctx: ctx, cancel: cancel}
	s.list = store.List
	mgr.onPoint = s.supersede
	return s
}

// Close stops the runs in progress (they stay saved, paused) and waits for them.
func (s *UpdateService) Close() {
	s.cancel()
	s.wg.Wait()
}

// audit records the action on each node, written before it runs; the returned
// function settles the records with the outcome.
func (s *UpdateService) audit(actor, action, rolloutID string, nodes []string) func(error) {
	if actor == "" {
		actor = "unknown"
	}
	var recs []*models.NodeAction
	for _, name := range nodes {
		var n models.Node
		if err := s.db.DB().Select("id", "name").Where("name = ?", name).Take(&n).Error; err != nil {
			continue
		}
		rec := &models.NodeAction{Actor: actor, NodeID: n.ID, NodeName: n.Name, Area: "update", Action: action, Target: rolloutID, Result: models.NodeActionStarted}
		if err := s.db.DB().Create(rec).Error; err != nil {
			s.log.WithError(err).Warn("Could not record an update action")
			continue
		}
		recs = append(recs, rec)
	}
	return func(err error) {
		cols := map[string]any{"result": models.NodeActionOK}
		if err != nil {
			cols = map[string]any{"result": models.NodeActionFailed, "detail": err.Error()}
		}
		for _, rec := range recs {
			if uerr := s.db.DB().Model(rec).Updates(cols).Error; uerr != nil {
				s.log.WithError(uerr).Warn("Could not settle an update record")
			}
		}
	}
}

func nodeNames(r *rollout.Rollout) []string {
	out := make([]string, 0, len(r.Nodes))
	for i := range r.Nodes {
		out = append(out, r.Nodes[i].Step.Node)
	}
	return out
}

// Start reads the cluster again, builds the plan, saves the rollout and begins it.
// It refuses an empty plan; a node that is in another rollout refuses it too.
func (s *UpdateService) Start(ctx context.Context, actor string, req UpdatePlanRequest) (*rollout.Rollout, error) {
	if req.Scope != string(updateplan.ScopeAll) && req.Scope != string(updateplan.ScopeSecurity) && req.Scope != "" {
		return nil, fmt.Errorf("%w: scope must be \"security\" or \"all\"", ErrInvalidInput)
	}
	if req.Scope != string(updateplan.ScopeAll) && !securityOnlyReady {
		return nil, fmt.Errorf("%w: updates limited to security updates are not available yet, because the nodes do not report which updates are security ones; choose scope \"all\"", ErrInvalidInput)
	}
	view, err := s.planner.Plan(ctx, req)
	if err != nil {
		return nil, err
	}
	steps := 0
	for _, b := range view.Plan.Batches {
		steps += len(b.Steps)
	}
	if steps == 0 {
		return nil, fmt.Errorf("%w: nothing to update: %s", ErrConflict, planWhy(view))
	}
	if err := checkNetbootConfirmed(view); err != nil {
		return nil, err
	}
	settings := rollout.Settings{
		Scope:               string(view.Options.Scope),
		TargetK3s:           view.Options.TargetK3s,
		AllowNetboot:        trueKeys(view.Options.ConfirmedNetboot),
		ConfirmedMigrations: trueKeys(view.Options.ConfirmedMigrations),
		AutoRollbackFailing: view.Options.AutoRollbackFailing,
		SoakSeconds:         view.Options.SoakSeconds,
	}
	r, err := s.mgr.Create(req.Cluster, view.Plan, settings)
	if err != nil {
		return nil, err
	}
	settle := s.audit(actor, "start", r.ID, nodeNames(r))
	s.launch(settle, func(ctx context.Context) error { return s.mgr.Run(ctx, r.ID) }, r.ID)
	return r, nil
}

// checkNetbootConfirmed refuses, before anything is saved or changed, a plan that upgrades or restarts a node that
// boots from the network when a person did not confirm that node: it may not come back without someone at the machine.
func checkNetbootConfirmed(view *UpdatePlanView) error {
	boot := map[string]bool{}
	for _, f := range view.Facts {
		boot[f.Name] = f.Netboot
	}
	var holds []string
	for _, b := range view.Plan.Batches {
		for _, st := range b.Steps {
			if boot[st.Node] && (st.Packages || st.Reboot) && !view.Options.ConfirmedNetboot[st.Node] {
				holds = append(holds, st.Node)
			}
		}
	}
	if len(holds) > 0 {
		return fmt.Errorf("%w: %s boots from the network and may not come back from a restart without someone at the machine; confirm each of them first", ErrConflict, strings.Join(holds, ", "))
	}
	return nil
}

// planWhy says why a plan has no steps: what it refused, or that nothing waits.
func planWhy(v *UpdatePlanView) string {
	var parts []string
	for _, r := range v.Plan.Refusals {
		parts = append(parts, r.Node+": "+r.Reason)
	}
	if len(parts) == 0 {
		return "no node has anything waiting"
	}
	return strings.Join(parts, "; ")
}

func trueKeys(m map[string]bool) []string {
	var out []string
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// launch runs fn in the background and settles the audit records with its outcome.
func (s *UpdateService) launch(settle func(error), fn func(context.Context) error, id string) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := fn(s.ctx)
		settle(err)
		if err != nil {
			s.log.WithError(err).WithField("rollout", id).Warn("Rollout stopped")
		}
	}()
}

// Resume goes on with a paused rollout. The cluster is read again first and the holds
// are rechecked for every node that has not been started: a node that stopped being
// ready, lost its restore point support, or grew an unconfirmed risk stops the run.
func (s *UpdateService) Resume(ctx context.Context, actor, id string) (*rollout.Rollout, error) {
	r, err := s.store.Load(id)
	if err != nil {
		return nil, err
	}
	if r.Status != rollout.StatusPaused && r.Status != rollout.StatusReady {
		return nil, fmt.Errorf("%w: rollout %s is %s, not paused", ErrConflict, id, r.Status)
	}
	if err := s.recheck(ctx, r); err != nil {
		return nil, err
	}
	settle := s.audit(actor, "resume", id, nodeNames(r))
	s.launch(settle, func(ctx context.Context) error { return s.mgr.Run(ctx, id) }, id)
	return r, nil
}

// recheck reads the facts again and refuses what the plan would have held.
func (s *UpdateService) recheck(ctx context.Context, r *rollout.Rollout) error {
	facts, _, err := GatherUpdateFacts(ctx, s.planner.src, r.Cluster)
	if err != nil {
		return err
	}
	byName := make(map[string]updateplan.Node, len(facts))
	for _, f := range facts {
		byName[f.Name] = f
	}
	allowNetboot := map[string]bool{}
	for _, n := range r.Settings.AllowNetboot {
		allowNetboot[n] = true
	}
	confirmed := map[string]bool{}
	for _, n := range r.Settings.ConfirmedMigrations {
		confirmed[n] = true
	}
	scope := updateplan.Scope(r.Settings.Scope)
	if scope == "" {
		scope = updateplan.ScopeAll // saved before scopes were recorded
	}
	var holds []string
	for i := range r.Nodes {
		ns := &r.Nodes[i]
		if ns.Skipped || ns.RolledBack || ns.Phase >= rollout.PhaseDone || ns.InFlight != "" || ns.Phase >= rollout.PhaseMaintenance {
			continue // started already: the engine's own gates decide the rest
		}
		name := ns.Step.Node
		f, ok := byName[name]
		switch {
		case !ok:
			holds = append(holds, name+": no longer in the cluster")
		case !f.Ready:
			holds = append(holds, name+": not ready")
		case f.Role == updateplan.RoleServer && !f.EtcdHealthy:
			holds = append(holds, name+": its etcd member is not healthy")
		case ns.Step.Packages && !ns.Step.NoRestorePoint && !f.RestorePointOK:
			holds = append(holds, name+": no restore point is possible any more")
		case ns.Step.Packages && f.Netboot && !allowNetboot[name]:
			holds = append(holds, name+": a netboot node needs its own confirmation")
		case ns.Step.Packages && len(f.MigratingFor(scope)) > 0 && !confirmed[name]:
			holds = append(holds, name+": data-migrating packages ("+strings.Join(f.MigratingFor(scope), ", ")+") are not confirmed")
		}
	}
	if len(holds) > 0 {
		return fmt.Errorf("%w: the cluster changed since this update was planned: %s", ErrConflict, strings.Join(holds, "; "))
	}
	return nil
}

// Skip leaves the paused node as it is and moves on.
func (s *UpdateService) Skip(ctx context.Context, actor, id string) error {
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if r.Status != rollout.StatusPaused {
		return fmt.Errorf("%w: rollout %s is %s, not paused", ErrConflict, id, r.Status)
	}
	node := ""
	if r.Cursor < len(r.Nodes) {
		node = r.Nodes[r.Cursor].Step.Node
	}
	settle := s.audit(actor, "skip", id, []string{node})
	err = s.mgr.Skip(ctx, id)
	settle(err)
	return err
}

// Abort ends the rollout; a run in progress is cancelled.
func (s *UpdateService) Abort(ctx context.Context, actor, id string) error {
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if r.Status == rollout.StatusDone || r.Status == rollout.StatusAborted {
		return fmt.Errorf("%w: rollout %s is %s", ErrConflict, id, r.Status)
	}
	settle := s.audit(actor, "abort", id, nodeNames(r))
	err = s.mgr.Abort(ctx, id)
	settle(err)
	return err
}

// Pause asks a running rollout to stop once the node it is on is done and healthy.
func (s *UpdateService) Pause(ctx context.Context, actor, id string) error {
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if r.Status != rollout.StatusRunning {
		return fmt.Errorf("%w: rollout %s is %s, not running", ErrConflict, id, r.Status)
	}
	settle := s.audit(actor, "pause", id, nodeNames(r))
	err = s.mgr.Pause(id)
	if errors.Is(err, rollout.ErrNotRunning) {
		err = fmt.Errorf("%w: %v", ErrConflict, err)
	}
	settle(err)
	return err
}

// Rollback undoes one node from its restore point, in the background (a package
// restore can take minutes). Irreversible parts need confirm.
func (s *UpdateService) Rollback(ctx context.Context, actor, id, node string, confirm bool) error {
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if r.MinorBack.Holds() {
		return fmt.Errorf("%w: %v", ErrConflict, rollout.ErrClusterRollback)
	}
	found := false
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node == node {
			found = true
			if r.Nodes[i].Step.Irreversible && !confirm {
				return rollout.ErrNeedsConfirm
			}
		}
	}
	if !found {
		return fmt.Errorf("%w: node %s is not in rollout %s", ErrNotFound, node, id)
	}
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node == node && !r.Nodes[i].HoldsRestorePoint() {
			return fmt.Errorf("%w: %s has nothing to roll back in rollout %s: it was not changed, it was rolled back already, or its restore point was let go of", ErrConflict, node, id)
		}
	}
	newer, err := s.newerChange(id, node)
	if err != nil {
		return err // a rollback is refused when it cannot be shown that nothing newer changed the node
	}
	if newer != "" {
		return fmt.Errorf("%w: %s was updated again by %s after this update, so rolling this one back would undo that newer update too; roll the newer update back instead, or choose Keep as it is here", ErrConflict, node, newer)
	}
	if _, err := s.mgr.Engine(id); err != nil {
		return err
	}
	settle := s.audit(actor, "rollback", id, []string{node})
	s.launch(settle, func(ctx context.Context) error { return s.mgr.Rollback(ctx, id, node, confirm) }, id)
	return nil
}

// ReleaseNode lets a person give up the rollback of one node of an ended rollout. The
// K3s restore point is unpinned on the node first, so it can be pruned again; only
// then is the record marked and the node freed. If the node cannot be reached nothing
// changes, and the person can try again.
func (s *UpdateService) ReleaseNode(ctx context.Context, actor, id, node string) error {
	r, err := s.store.Load(id)
	if err != nil {
		return err
	}
	if r.Status != rollout.StatusAborted && r.Status != rollout.StatusDone {
		return fmt.Errorf("%w: rollout %s has not ended", ErrConflict, id)
	}
	if r.MinorBack.Holds() {
		return fmt.Errorf("%w: %v", ErrConflict, rollout.ErrClusterRollback)
	}
	var ns *rollout.NodeState
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node == node {
			ns = &r.Nodes[i]
		}
	}
	if ns == nil {
		return fmt.Errorf("%w: node %s is not in rollout %s", ErrNotFound, node, id)
	}
	if !ns.HoldsRestorePoint() {
		return fmt.Errorf("%w: rollout %s holds nothing of %s", ErrConflict, id, node)
	}
	settle := s.audit(actor, "release", id, []string{node})
	err = s.release(ctx, ns, node, id)
	settle(err)
	return err
}

func (s *UpdateService) release(ctx context.Context, ns *rollout.NodeState, node, id string) error {
	if err := s.releasePoint(ctx, ns, node, id); err != nil {
		return err
	}
	// The node is the person's again: end the upgrade mode the rollout kept it in, so
	// nothing renews it any more. A failure here is reported; the release itself stands.
	if s.maint != nil {
		if err := s.maint.End(node); err != nil {
			return fmt.Errorf("%s was released, but its upgrade mode could not be ended (%w); end it from the node's page", node, err)
		}
	}
	return nil
}

// releasePoint unpins the node's K3s restore point and marks the node released in the
// rollout's record. Nothing is changed when the node cannot be reached.
func (s *UpdateService) releasePoint(ctx context.Context, ns *rollout.NodeState, node, id string) error {
	if ns.Restore != nil && ns.Restore.K3sRef != "" && s.agent != nil {
		n, err := nodeByName(s.db, node)
		if err != nil {
			return err
		}
		if err := s.agent.UnpinK3sRestorePoint(ctx, n, ns.Restore.K3sRef); err != nil {
			return fmt.Errorf("the K3s restore point on %s could not be released (%w); nothing was changed", node, err)
		}
	}
	return s.store.ReleaseNode(id, node)
}

// supersede lets go of the restore point that a finished update still keeps for this node, once the newer update
// has saved its own for it: the older point must not stay pinned for ever, and must not be given up before the newer
// one exists. A point that cannot be released now stays (it is logged, and a rollback of the older update is refused
// while a newer update has changed the node, so it can never undo the newer one); it can be released by hand.
func (s *UpdateService) supersede(ctx context.Context, newID, node string) {
	old, err := s.store.List(false)
	if err != nil {
		s.log.WithError(err).WithField("rollout", newID).Warn("Could not look for earlier restore points")
		return
	}
	for _, o := range old {
		if o.ID == newID || o.Status != rollout.StatusDone {
			continue
		}
		for i := range o.Nodes {
			ns := &o.Nodes[i]
			if ns.Step.Node != node || !ns.HoldsRestorePoint() {
				continue
			}
			if err := s.releasePoint(ctx, ns, node, o.ID); err != nil {
				s.log.WithError(err).WithField("rollout", o.ID).WithField("node", node).Warn("An earlier restore point was kept")
			}
		}
	}
}

// newerChange names the newer update that changed the node after this one, "" when none did. A rollback of this
// update would put the node back to before that newer update too.
func (s *UpdateService) newerChange(id, node string) (string, error) {
	all, err := s.list(false) // newest first
	if err != nil {
		return "", fmt.Errorf("the earlier updates could not be listed, so it cannot be checked that no newer update changed %s: %w", node, err)
	}
	for _, o := range all {
		if o.ID == id {
			return "", nil
		}
		for i := range o.Nodes {
			if o.Nodes[i].Step.Node == node && o.Nodes[i].Changed {
				return o.ID, nil
			}
		}
	}
	return "", nil
}

// Get returns one rollout.
func (s *UpdateService) Get(id string) (*rollout.Rollout, error) { return s.store.Load(id) }

// List returns the rollouts, newest first; only those that have not ended when active is set.
func (s *UpdateService) List(active bool) ([]*rollout.Rollout, error) { return s.store.List(active) }
