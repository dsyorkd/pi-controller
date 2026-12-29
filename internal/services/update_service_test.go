package services

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// okCluster, okMaint and gateNode make every engine step succeed; gateNode can hold the package step.
type okCluster struct{}

func (okCluster) Cordon(context.Context, string) error         { return nil }
func (okCluster) Uncordon(context.Context, string) error       { return nil }
func (okCluster) Drain(context.Context, string) error          { return nil }
func (okCluster) WaitReady(context.Context, string) error      { return nil }
func (okCluster) ServersHealthy(context.Context, string) error { return nil }

type okMaint struct{}

func (okMaint) Start(string) error { return nil }
func (okMaint) End(string) error   { return nil }

type recMaint struct {
	mu    sync.Mutex
	ended []string
	err   error
}

func (*recMaint) Start(string) error { return nil }
func (m *recMaint) End(n string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = append(m.ended, n)
	return m.err
}

type gateNode struct {
	hold    chan struct{} // when non-nil, UpgradePackages waits for it to close
	mu      sync.Mutex
	changed []string
}

func (g *gateNode) SaveRestorePoint(_ context.Context, node, id string, st updateplan.Step) (*rollout.RestorePoint, error) {
	return &rollout.RestorePoint{Ref: "rp-" + node, K3sRef: id, K3sBinary: st.K3s}, nil
}

func (g *gateNode) UpgradePackages(ctx context.Context, node string) error {
	if g.hold != nil {
		select {
		case <-g.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	g.mu.Lock()
	g.changed = append(g.changed, node)
	g.mu.Unlock()
	return nil
}
func (g *gateNode) UpgradeK3s(context.Context, string) error                              { return nil }
func (g *gateNode) Reboot(context.Context, string) error                                  { return nil }
func (g *gateNode) WaitAgent(context.Context, string) error                               { return nil }
func (g *gateNode) RollbackPackages(context.Context, string, *rollout.RestorePoint) error { return nil }
func (g *gateNode) RollbackK3s(context.Context, string, *rollout.RestorePoint) error      { return nil }

type fakeUnpin struct {
	err   error
	unpin []string
}

func (f *fakeUnpin) SaveK3sRestorePoint(context.Context, *models.Node, string) (*pb.K3SRestorePoint, error) {
	return nil, errors.New("not used")
}
func (f *fakeUnpin) UpgradeK3s(context.Context, *models.Node, string) error  { return nil }
func (f *fakeUnpin) RollbackK3s(context.Context, *models.Node, string) error { return nil }
func (f *fakeUnpin) PinK3sRestorePoint(context.Context, *models.Node, string, string) error {
	return nil
}
func (f *fakeUnpin) UnpinK3sRestorePoint(_ context.Context, n *models.Node, id string) error {
	f.unpin = append(f.unpin, n.Name+"/"+id)
	return f.err
}

type updateFx struct {
	svc   *UpdateService
	src   *fakeSources
	store *RolloutStore
	node  *gateNode
	agent *fakeUnpin
	maint *recMaint
	db    *k3sFixture
}

func newUpdateFx(t *testing.T) *updateFx {
	t.Helper()
	fx := newK3sFixture(t)
	nodes := []models.Node{
		{Name: "s1", Role: models.NodeRoleMaster, Architecture: "arm64"},
		{Name: "w1", Role: models.NodeRoleWorker},
		{Name: "w2", Role: models.NodeRoleWorker},
	}
	for i := range nodes {
		n := fx.addNode(t, nodes[i].Name, "10.7.0."+string(rune('1'+i)), "02:00:00:00:07:0"+string(rune('1'+i)))
		nodes[i].ID = n.ID
	}
	src := &fakeSources{
		nodes: nodes,
		inv: map[string]*pb.GetSystemInventoryResponse{
			"s1": {PackageManager: "apt", Updates: upd("curl")},
			"w1": {PackageManager: "apt", Updates: upd("curl")},
			"w2": {PackageManager: "apt", Updates: upd("curl")},
		},
		versions: map[string]*pb.PackageVersionsResponse{
			"s1": {RestoreSupported: true}, "w1": {RestoreSupported: true}, "w2": {RestoreSupported: true},
		},
		kube: map[string]KubeNodeFact{"s1": {Ready: true}, "w1": {Ready: true}, "w2": {Ready: true}},
		etcd: map[string]bool{"s1": true},
	}
	st := NewRolloutStore(fx.db)
	node := &gateNode{}
	build := func(*rollout.Rollout) (*rollout.Engine, error) {
		return &rollout.Engine{Cluster: okCluster{}, Node: node, Maint: okMaint{}, Store: st, Sleep: func(context.Context, time.Duration) {}}, nil
	}
	mgr := NewRolloutManager(st, build)
	agent := &fakeUnpin{}
	maint := &recMaint{}
	svc := NewUpdateService(fx.db, &UpdatePlanner{src: src}, mgr, st, agent, maint, logger.Default())
	t.Cleanup(svc.Close)
	return &updateFx{svc: svc, src: src, store: st, node: node, agent: agent, maint: maint, db: fx}
}

func waitStatus(t *testing.T, st *RolloutStore, id string, want rollout.Status) *rollout.Rollout {
	t.Helper()
	var r *rollout.Rollout
	require.Eventually(t, func() bool {
		var err error
		r, err = st.Load(id)
		return err == nil && r.Status == want
	}, 5*time.Second, 10*time.Millisecond, "rollout %s never became %s", id, want)
	return r
}

func allReq() UpdatePlanRequest {
	low := true
	_ = low
	return UpdatePlanRequest{Cluster: "home", Scope: "all", AllowLowQuorum: true, ConfirmedAPIHost: true}
}

func TestStartRunsTheRolloutAndWritesAnAuditRecordPerNode(t *testing.T) {
	f := newUpdateFx(t)
	r, err := f.svc.Start(context.Background(), "alice", allReq())
	require.NoError(t, err)
	assert.Regexp(t, `^ro-[0-9a-f]{16}$`, r.ID)
	got := waitStatus(t, f.store, r.ID, rollout.StatusDone)
	assert.Len(t, got.Nodes, 3)
	assert.ElementsMatch(t, []string{"s1", "w1", "w2"}, f.node.changed)

	var recs []models.NodeAction
	require.NoError(t, f.db.db.DB().Where("area = ? AND action = ?", "update", "start").Find(&recs).Error)
	require.Len(t, recs, 3)
	for _, rec := range recs {
		assert.Equal(t, "alice", rec.Actor)
		assert.Equal(t, r.ID, rec.Target)
	}
	require.Eventually(t, func() bool {
		var n int64
		f.db.db.DB().Model(&models.NodeAction{}).Where("area = ? AND result = ?", "update", models.NodeActionOK).Count(&n)
		return n == 3
	}, 5*time.Second, 10*time.Millisecond, "the records are settled when the run ends")
}

func TestStartRefusals(t *testing.T) {
	f := newUpdateFx(t)
	req := allReq()
	req.Scope = "weekly"
	_, err := f.svc.Start(context.Background(), "alice", req)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidInput), "an unknown scope is refused")

	// nothing waits: no steps
	f.src.inv = map[string]*pb.GetSystemInventoryResponse{"s1": {PackageManager: "apt"}, "w1": {PackageManager: "apt"}, "w2": {PackageManager: "apt"}}
	_, err = f.svc.Start(context.Background(), "alice", allReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	rs, lerr := f.store.List(false)
	require.NoError(t, lerr)
	assert.Empty(t, rs, "a refused start leaves nothing behind")
}

func TestStartReadsTheClusterItselfAndRefusesWhenANodeIsNotReady(t *testing.T) {
	f := newUpdateFx(t)
	f.src.kube["w1"] = KubeNodeFact{Ready: false}
	_, err := f.svc.Start(context.Background(), "alice", allReq())
	require.Error(t, err, "a node that is not ready stops the whole update, whatever the caller says")
	assert.True(t, errors.Is(err, ErrConflict))
	assert.Contains(t, err.Error(), "w1")
	rs, lerr := f.store.List(false)
	require.NoError(t, lerr)
	assert.Empty(t, rs)
}

func TestOneRolloutPerNodeWhileOneRuns(t *testing.T) {
	f := newUpdateFx(t)
	f.node.hold = make(chan struct{})
	r, err := f.svc.Start(context.Background(), "alice", allReq())
	require.NoError(t, err)
	_, err = f.svc.Start(context.Background(), "bob", allReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))

	require.NoError(t, f.svc.Abort(context.Background(), "alice", r.ID))
	got := waitStatus(t, f.store, r.ID, rollout.StatusAborted)
	assert.False(t, got.HoldsNodes(), "nothing was changed, so nothing is held")
	close(f.node.hold)
}

func TestResumeRechecksWhatHasNotStarted(t *testing.T) {
	f := newUpdateFx(t)
	st := f.store
	r, err := rollout.New("ro-fixed", "home", planFor(t, f))
	require.NoError(t, err)
	r.Settings = rollout.Settings{}
	require.NoError(t, st.Create(r))
	r.Status = rollout.StatusPaused
	require.NoError(t, st.Save(r))

	// w1 stopped being ready since the plan
	f.src.kube["w1"] = KubeNodeFact{Ready: false}
	_, err = f.svc.Resume(context.Background(), "alice", "ro-fixed")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	assert.Contains(t, err.Error(), "w1: not ready")

	// a netboot node needs its own confirmation, a missing restore point stops a package step
	f.src.kube["w1"] = KubeNodeFact{Ready: true}
	f.src.inv["w2"].Netboot = true
	f.src.versions["s1"] = &pb.PackageVersionsResponse{RestoreSupported: false, UnsupportedReason: "no cache"}
	_, err = f.svc.Resume(context.Background(), "alice", "ro-fixed")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "w2: a netboot node needs its own confirmation")
	assert.Contains(t, err.Error(), "s1: no restore point is possible any more")

	// all clear: it runs
	f.src.inv["w2"].Netboot = false
	f.src.versions["s1"] = &pb.PackageVersionsResponse{RestoreSupported: true}
	_, err = f.svc.Resume(context.Background(), "alice", "ro-fixed")
	require.NoError(t, err)
	waitStatus(t, st, "ro-fixed", rollout.StatusDone)

	_, err = f.svc.Resume(context.Background(), "alice", "ro-fixed")
	assert.True(t, errors.Is(err, ErrConflict), "a finished rollout does not resume")
}

func planFor(t *testing.T, f *updateFx) updateplan.Plan {
	t.Helper()
	view, err := f.svc.planner.Plan(context.Background(), allReq())
	require.NoError(t, err)
	return view.Plan
}

func TestReleaseNodeUnpinsTheK3sPointThenMarksTheRecord(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r := &rollout.Rollout{ID: "ro-rel", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{
		{Step: updateplan.Step{Node: "w1"}}, {Step: updateplan.Step{Node: "w2"}}}}
	require.NoError(t, f.store.Create(r))
	r.Status = rollout.StatusAborted
	r.Nodes[0].Changed, r.Nodes[0].Restore = true, &rollout.RestorePoint{K3sBinary: true, K3sRef: "ro-rel"}
	require.NoError(t, f.store.Save(r))

	err := f.svc.ReleaseNode(ctx, "alice", "ro-nope", "w1")
	assert.True(t, errors.Is(err, rollout.ErrNotFound))
	assert.True(t, errors.Is(f.svc.ReleaseNode(ctx, "alice", "ro-rel", "w2"), ErrConflict), "w2 holds nothing")

	// the node cannot be reached: nothing changes
	f.agent.err = errors.New("connection refused")
	require.Error(t, f.svc.ReleaseNode(ctx, "alice", "ro-rel", "w1"))
	got, _ := f.store.Load("ro-rel")
	assert.False(t, got.Nodes[0].Released)
	_, e := f.svc.mgr.Engine("ro-rel")
	assert.NoError(t, e, "still rollback-able")

	f.agent.err = nil
	require.NoError(t, f.svc.ReleaseNode(ctx, "alice", "ro-rel", "w1"))
	assert.Equal(t, []string{"w1/ro-rel", "w1/ro-rel"}, f.agent.unpin)
	got, _ = f.store.Load("ro-rel")
	assert.True(t, got.Nodes[0].Released)
	active, _ := f.svc.mgr.RolloutActive(ctx, "ro-rel")
	assert.False(t, active)

	var rec models.NodeAction
	require.NoError(t, f.db.db.DB().Where("action = ? AND result = ?", "release", models.NodeActionOK).Take(&rec).Error)
	assert.Equal(t, "alice", rec.Actor)
	var failed int64
	f.db.db.DB().Model(&models.NodeAction{}).Where("action = ? AND result = ?", "release", models.NodeActionFailed).Count(&failed)
	assert.EqualValues(t, 1, failed, "the failed attempt is on record too")
}

func TestReleaseEndsUpgradeModeAndTheKeeperStopsRenewing(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r := &rollout.Rollout{ID: "ro-um", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{{Step: updateplan.Step{Node: "w1"}}}}
	require.NoError(t, f.store.Create(r))
	r.Status = rollout.StatusAborted
	r.Nodes[0].Changed, r.Nodes[0].Restore = true, &rollout.RestorePoint{K3sBinary: true, K3sRef: "ro-um"}
	r.Nodes[0].Phase = rollout.PhasePackages
	require.NoError(t, f.store.Save(r))
	assert.True(t, r.Nodes[0].NeedsUpgradeMode(), "an unfinished rollback keeps the node in upgrade mode")

	require.NoError(t, f.svc.ReleaseNode(ctx, "alice", "ro-um", "w1"))
	assert.Equal(t, []string{"w1"}, f.maint.ended, "release ends upgrade mode")
	got, err := f.store.Load("ro-um")
	require.NoError(t, err)
	assert.True(t, got.Nodes[0].Released)
	assert.False(t, got.Nodes[0].NeedsUpgradeMode(), "a released node needs no upgrade mode, so nothing renews it")
}

func TestReleaseReportsAnUpgradeModeThatCouldNotBeEnded(t *testing.T) {
	f := newUpdateFx(t)
	r := &rollout.Rollout{ID: "ro-um2", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{{Step: updateplan.Step{Node: "w1"}}}}
	require.NoError(t, f.store.Create(r))
	r.Status = rollout.StatusAborted
	r.Nodes[0].Changed, r.Nodes[0].Restore = true, &rollout.RestorePoint{K3sBinary: true, K3sRef: "ro-um2"}
	require.NoError(t, f.store.Save(r))
	f.maint.err = errors.New("agent unreachable")
	err := f.svc.ReleaseNode(context.Background(), "alice", "ro-um2", "w1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upgrade mode")
	got, _ := f.store.Load("ro-um2")
	assert.True(t, got.Nodes[0].Released, "the release itself stands, and the keeper no longer renews the node")
}

func TestPauseAfterTheCurrentNodeIsAuditedAndRefusedWhenNotRunning(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	f.node.hold = make(chan struct{})
	r, err := f.svc.Start(ctx, "alice", allReq())
	require.NoError(t, err)
	waitStatus(t, f.store, r.ID, rollout.StatusRunning)
	require.NoError(t, f.svc.Pause(ctx, "alice", r.ID))
	close(f.node.hold) // the node in flight finishes; the next one must not start
	got := waitStatus(t, f.store, r.ID, rollout.StatusPaused)
	assert.Contains(t, got.Message, "paused by a person")

	var rec models.NodeAction
	require.NoError(t, f.db.db.DB().Where("action = ? AND result = ?", "pause", models.NodeActionOK).First(&rec).Error)
	assert.Equal(t, "alice", rec.Actor)

	// a paused rollout is not running: nothing to pause, and nothing is recorded as done
	err = f.svc.Pause(ctx, "alice", r.ID)
	assert.True(t, errors.Is(err, ErrConflict), "got %v", err)
	assert.True(t, errors.Is(f.svc.Pause(ctx, "alice", "ro-nope"), rollout.ErrNotFound))
}

func TestSecurityOnlyUpgradesOnlyTheSecurityPackagesAndSaysWhatItLeftOut(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	f.src.inv = map[string]*pb.GetSystemInventoryResponse{
		"s1": {PackageManager: "apt", Updates: []*pb.PackageUpdateInfo{{Name: "openssl", Security: "security"}, {Name: "vim", Security: "other"}}, Restart: &pb.RestartInfo{State: "no"}},
		"w1": {PackageManager: "apt", Updates: []*pb.PackageUpdateInfo{{Name: "curl", Security: "unknown"}, {Name: "tmux"}}, Restart: &pb.RestartInfo{State: "no"}},
		"w2": {PackageManager: "apt", Updates: []*pb.PackageUpdateInfo{{Name: "libc6", Security: "security"}}, Restart: &pb.RestartInfo{State: "unknown", UnknownReason: "no needrestart"}},
	}
	req := allReq()
	req.Scope = "security"
	view, err := f.svc.planner.Plan(ctx, req)
	require.NoError(t, err)
	names := map[string][]string{}
	for _, b := range view.Plan.Batches {
		for _, st := range b.Steps {
			names[st.Node] = st.PackageNames
		}
	}
	assert.Equal(t, []string{"openssl"}, names["s1"], "only the security package, not vim")
	assert.Equal(t, []string{"libc6"}, names["w2"])
	_, planned := names["w1"]
	assert.False(t, planned, "w1 has only unclassed updates: nothing is planned for it")
	joined := strings.Join(view.Plan.Warnings, "\n")
	assert.Contains(t, joined, "2 updates could not be classed", "the plan says what it left out")
	assert.Contains(t, joined, "w1 (2)")
	assert.Contains(t, joined, "not fully patched")
	assert.Contains(t, joined, "w2", "a node that cannot tell whether it must restart is named, and is not restarted")

	// the same nodes under scope all: the unclassed updates are in
	req.Scope = "all"
	view, err = f.svc.planner.Plan(ctx, req)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, b := range view.Plan.Batches {
		for _, st := range b.Steps {
			got[st.Node] = true
			assert.Empty(t, st.PackageNames, "scope all upgrades everything")
		}
	}
	assert.True(t, got["w1"])
}

func TestStartRefusesANetworkBootNodeThatNobodyConfirmed(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	f.src.inv["w1"] = &pb.GetSystemInventoryResponse{PackageManager: "apt", Netboot: true, Updates: upd("curl")}
	_, err := f.svc.Start(ctx, "alice", allReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	assert.Contains(t, err.Error(), "w1")
	assert.Contains(t, err.Error(), "someone at the machine")
	var saved int
	rs, _ := f.store.List(false)
	saved = len(rs)
	assert.Zero(t, saved, "nothing was saved or started")

	// confirming another node does not cover it
	req := allReq()
	req.ConfirmedNetboot = map[string]bool{"w2": true}
	_, err = f.svc.Start(ctx, "alice", req)
	require.Error(t, err)

	req.ConfirmedNetboot = map[string]bool{"w1": true}
	r, err := f.svc.Start(ctx, "alice", req)
	require.NoError(t, err)
	assert.Equal(t, []string{"w1"}, trueKeys(map[string]bool{"w1": true}))
	waitStatus(t, f.store, r.ID, rollout.StatusDone)
}

func TestAFinishedUpdateKeepsItsRestorePointsUntilANewerUpdateOrAPersonLetsGo(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r := &rollout.Rollout{ID: "ro-old", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{
		{Step: updateplan.Step{Node: "w1", Packages: true}}, {Step: updateplan.Step{Node: "w2", Packages: true}}}}
	require.NoError(t, f.store.Create(r))
	r.Status = rollout.StatusDone
	for i := range r.Nodes {
		r.Nodes[i].Changed = true
		r.Nodes[i].Restore = &rollout.RestorePoint{K3sBinary: true, K3sRef: "ro-old"}
	}
	require.NoError(t, f.store.Save(r))

	// it still counts as holding, can be rolled back, and does not stop a newer update
	active, known := f.svc.mgr.RolloutActive(ctx, "ro-old")
	assert.True(t, active && known)
	_, err := f.svc.mgr.Engine("ro-old")
	require.NoError(t, err)
	assert.True(t, errors.Is(f.svc.Rollback(ctx, "alice", "ro-old", "s1", false), ErrNotFound), "s1 is not in it")

	// a newer update that covers w1 and w2 lets the old points go, and is not blocked
	nr, err := f.svc.Start(ctx, "alice", allReq())
	require.NoError(t, err)
	waitStatus(t, f.store, nr.ID, rollout.StatusDone)
	old, err := f.store.Load("ro-old")
	require.NoError(t, err)
	assert.True(t, old.Nodes[0].Released && old.Nodes[1].Released)
	assert.ElementsMatch(t, []string{"w1/ro-old", "w2/ro-old"}, f.agent.unpin[len(f.agent.unpin)-2:])
	assert.False(t, old.KeepsRestorePoints())
	_, err = f.svc.mgr.Engine("ro-old")
	assert.True(t, errors.Is(err, ErrConflict), "nothing left to roll back there")
	err = f.svc.Rollback(ctx, "alice", "ro-old", "w1", false)
	assert.True(t, errors.Is(err, ErrConflict))
	// the newer update holds its own points now
	got, _ := f.store.Load(nr.ID)
	assert.True(t, got.KeepsRestorePoints())
}

func TestARollbackAfterTheUpdateIsDoneRunsAndReleasesTheNode(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r, err := f.svc.Start(ctx, "alice", allReq())
	require.NoError(t, err)
	waitStatus(t, f.store, r.ID, rollout.StatusDone)
	require.NoError(t, f.svc.Rollback(ctx, "alice", r.ID, "w1", false))
	require.Eventually(t, func() bool {
		got, _ := f.store.Load(r.ID)
		return got != nil && got.Nodes[indexOfNode(got, "w1")].RolledBack
	}, 5*time.Second, 10*time.Millisecond)
	got, _ := f.store.Load(r.ID)
	assert.Equal(t, rollout.StatusDone, got.Status)
	assert.True(t, got.KeepsRestorePoints(), "the other nodes can still be rolled back")
}

func indexOfNode(r *rollout.Rollout, node string) int {
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node == node {
			return i
		}
	}
	return -1
}

func TestTheOlderPointIsLetGoOnlyOnceTheNewerUpdateHasSavedItsOwn(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r := &rollout.Rollout{ID: "ro-old", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{
		{Step: updateplan.Step{Node: "w1", Packages: true}}}}
	require.NoError(t, f.store.Create(r))
	r.Status = rollout.StatusDone
	r.Nodes[0].Changed, r.Nodes[0].Restore = true, &rollout.RestorePoint{K3sBinary: true, K3sRef: "ro-old"}
	require.NoError(t, f.store.Save(r))

	f.node.hold = make(chan struct{}) // the newer update waits at its package upgrade, after its point is saved
	nr, err := f.svc.Start(ctx, "alice", allReq())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		old, _ := f.store.Load("ro-old")
		return old != nil && old.Nodes[0].Released
	}, 5*time.Second, 10*time.Millisecond, "the older point goes once the newer one is saved")
	got, _ := f.store.Load(nr.ID)
	w1 := got.Nodes[indexOfNode(got, "w1")]
	assert.NotNil(t, w1.Restore, "the newer update has its own point by then")
	close(f.node.hold)
	waitStatus(t, f.store, nr.ID, rollout.StatusDone)
}

func TestARollbackOfAnOlderUpdateIsRefusedOnceANewerOneChangedTheNode(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	old := &rollout.Rollout{ID: "ro-a-old", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{{Step: updateplan.Step{Node: "w1", Packages: true}}}}
	require.NoError(t, f.store.Create(old))
	old.Status = rollout.StatusDone
	old.Nodes[0].Changed, old.Nodes[0].Restore = true, &rollout.RestorePoint{K3sRef: "ro-a-old"}
	require.NoError(t, f.store.Save(old))
	time.Sleep(20 * time.Millisecond)
	newer := &rollout.Rollout{ID: "ro-b-new", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{{Step: updateplan.Step{Node: "w1", Packages: true}}}}
	require.NoError(t, f.store.Create(newer))
	newer.Status = rollout.StatusDone
	newer.Nodes[0].Changed, newer.Nodes[0].Restore = true, &rollout.RestorePoint{K3sRef: "ro-b-new"}
	require.NoError(t, f.store.Save(newer))

	// the older point could not be let go (the node did not answer), so it is still held ...
	err := f.svc.Rollback(ctx, "alice", "ro-a-old", "w1", false)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	assert.Contains(t, err.Error(), "ro-b-new")
	assert.Contains(t, err.Error(), "undo that newer update")
	// ... but the newer update can be rolled back
	require.NoError(t, f.svc.Rollback(ctx, "alice", "ro-b-new", "w1", false))
}

func TestARollbackIsRefusedWhenTheSavedUpdatesCannotBeListed(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	old := &rollout.Rollout{ID: "ro-list", Cluster: "home", Status: rollout.StatusReady, Nodes: []rollout.NodeState{{Step: updateplan.Step{Node: "w1", Packages: true}}}}
	require.NoError(t, f.store.Create(old))
	old.Status = rollout.StatusDone
	old.Nodes[0].Changed, old.Nodes[0].Restore = true, &rollout.RestorePoint{K3sRef: "ro-list"}
	require.NoError(t, f.store.Save(old))

	f.svc.list = func(bool) ([]*rollout.Rollout, error) { return nil, errors.New("database is locked") }
	err := f.svc.Rollback(ctx, "alice", "ro-list", "w1", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be checked")
	assert.False(t, errors.Is(err, ErrConflict), "this is a failure to check, not a conflict")
	got, _ := f.store.Load("ro-list")
	assert.False(t, got.Nodes[0].RolledBack, "nothing was rolled back")
}

func TestNothingPerNodeIsAllowedWhileAClusterRollbackHoldsTheUpdate(t *testing.T) {
	f := newUpdateFx(t)
	ctx := context.Background()
	r, err := f.svc.Start(ctx, "alice", allReq())
	require.NoError(t, err)
	waitStatus(t, f.store, r.ID, rollout.StatusDone)
	got, _ := f.store.Load(r.ID)
	got.MinorBack = &rollout.MinorBack{Phase: rollout.MinorBackFailed, Servers: []string{"w1"}}
	require.NoError(t, f.store.Save(got))

	assert.True(t, errors.Is(f.svc.Rollback(ctx, "alice", r.ID, "w1", false), ErrConflict))
	assert.True(t, errors.Is(f.svc.ReleaseNode(ctx, "alice", r.ID, "w1"), ErrConflict))
	_, err = f.svc.Start(ctx, "alice", allReq())
	assert.True(t, errors.Is(err, ErrNodeInRollout) || errors.Is(err, ErrConflict), "a new update on the held node: %v", err)
}
