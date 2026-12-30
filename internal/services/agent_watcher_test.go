package services

import (
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// lifeAgent stands in for node agents: nodes in down do not answer, and K3s on
// a node is installed until it is told to go.
type lifeAgent struct {
	mu        sync.Mutex
	down      map[string]bool
	rejected  map[string]bool // answer, but with an Unauthenticated error
	installed map[string]bool
	removed   []string
}

func newLifeAgent() *lifeAgent {
	return &lifeAgent{down: map[string]bool{}, rejected: map[string]bool{}, installed: map[string]bool{}}
}

func (a *lifeAgent) setDown(name string, v bool) { a.mu.Lock(); a.down[name] = v; a.mu.Unlock() }

func (a *lifeAgent) InstallK3s(context.Context, *models.Node, *pb.InstallK3SRequest) error {
	return nil
}

func (a *lifeAgent) UninstallK3s(_ context.Context, n *models.Node) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down[n.Name] {
		return errors.New("agent down")
	}
	a.installed[n.Name] = false
	a.removed = append(a.removed, n.Name)
	return nil
}

func (a *lifeAgent) K3sStatus(_ context.Context, n *models.Node, _ bool) (*pb.GetK3SStatusResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down[n.Name] {
		return nil, errors.New("agent down")
	}
	if a.rejected[n.Name] {
		return nil, status.Error(codes.Unauthenticated, "bad token")
	}
	if a.installed[n.Name] {
		return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLED, Version: "v1.34.13+k3s1"}, nil
	}
	return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_NOT_INSTALLED}, nil
}

// fakeKube records what is done to the cluster.
type fakeKube struct {
	mu       sync.Mutex
	calls    []string
	piNodes  map[string]k8s.PiNodeState
	drainErr error
	ready    map[string]bool // nodes Kubernetes sees as Ready; others are NotReady
	readyErr error
	onSync   func()           // called when a PiNode resource is written: lets a test make a pass slow
	gone     map[string]bool  // nodes deleted from Kubernetes
	servers  []k8s.ServerNode // what ListServerNodes reports; DeleteNode removes from it
}

func (f *fakeKube) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeKube) DrainNode(_ context.Context, n string) error {
	f.rec("drain " + n)
	return f.drainErr
}
func (f *fakeKube) DeleteNode(_ context.Context, n string) error {
	f.rec("delete " + n)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone == nil {
		f.gone = map[string]bool{}
	}
	f.gone[n] = true
	for i, sn := range f.servers {
		if sn.Name == n {
			f.servers = append(f.servers[:i], f.servers[i+1:]...)
			break
		}
	}
	return nil
}
func (f *fakeKube) ListServerNodes(context.Context) ([]k8s.ServerNode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]k8s.ServerNode(nil), f.servers...), f.readyErr
}
func (f *fakeKube) NodeExists(_ context.Context, n string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.gone[n], f.readyErr
}
func (f *fakeKube) NodeNotReady(_ context.Context, n string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.ready[n], f.readyErr
}
func (f *fakeKube) EnsurePiNodeCRD(context.Context) error { f.rec("crd"); return nil }
func (f *fakeKube) SyncPiNode(_ context.Context, s k8s.PiNodeState) error {
	if f.onSync != nil {
		f.onSync()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.piNodes == nil {
		f.piNodes = map[string]k8s.PiNodeState{}
	}
	f.piNodes[s.Name] = s
	return nil
}
func (f *fakeKube) DeletePiNode(_ context.Context, n string) error {
	f.rec("delete-pinode " + n)
	return nil
}

func (f *fakeKube) has(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

type lifeFixture struct {
	db      *storage.Database
	agent   *lifeAgent
	kube    *fakeKube
	k3s     *K3sService
	watcher *AgentWatcher
	life    *AgentLifecycle
	clock   time.Time
	skew    time.Duration // how far the wall clock the watcher reads is ahead of the steady clock
	cluster *models.Cluster
	master  *models.Node
	worker  *models.Node
}

const testGrace = 10 * time.Minute

func newLifeFixture(t *testing.T) *lifeFixture {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	f := &lifeFixture{db: db, agent: newLifeAgent(), kube: &fakeKube{}, clock: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	factory := func([]byte) (KubeNodeManager, error) { return f.kube, nil }
	f.k3s = NewK3sService(db, log, f.agent)
	f.k3s.pollInterval = time.Millisecond
	f.k3s.uninstallWait = time.Second
	f.k3s.SetKube(factory)
	t.Cleanup(f.k3s.Close)

	f.watcher = NewAgentWatcher(db, log, f.agent, f.k3s, factory, testGrace)
	f.watcher.now = func() time.Time { return f.clock.Add(f.skew) }
	start := f.clock
	f.watcher.mono = func() time.Duration { return f.clock.Sub(start) }
	f.watcher.interval = time.Hour // these tests move the clock by minutes between passes
	f.life = NewAgentLifecycle(db, f.k3s)
	f.life.now = func() time.Time { return f.clock }

	f.cluster = &models.Cluster{Name: "home", Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString([]byte("kc")), MasterEndpoint: "https://10.0.0.10:6443"}
	require.NoError(t, db.DB().Create(f.cluster).Error)
	f.master = f.addNode(t, "master", "10.0.0.10", models.NodeRoleMaster)
	f.worker = f.addNode(t, "worker", "10.0.0.11", models.NodeRoleWorker)
	return f
}

func (f *lifeFixture) addNode(t *testing.T, name, ip string, role models.NodeRole) *models.Node {
	t.Helper()
	cid := f.cluster.ID
	n := &models.Node{Name: name, NodeName: name, IPAddress: ip, MACAddress: "02:00:00:00:00:" + ip[len(ip)-2:], AgentToken: "tok-" + name,
		Status: models.NodeStatusReady, Role: role, ClusterID: &cid}
	require.NoError(t, f.db.DB().Create(n).Error)
	f.agent.installed[name] = true
	return n
}

func (f *lifeFixture) node(t *testing.T, id uint) models.Node {
	t.Helper()
	var n models.Node
	require.NoError(t, f.db.DB().Unscoped().First(&n, id).Error)
	return n
}

func (f *lifeFixture) check() { f.watcher.CheckAll(context.Background()) }

func (f *lifeFixture) advance(d time.Duration) { f.clock = f.clock.Add(d) }

func TestWatcher_HealthyAgentsAreRecordedAndMirroredToPiNodes(t *testing.T) {
	f := newLifeFixture(t)
	f.check()

	w := f.node(t, f.worker.ID)
	require.NotNil(t, w.AgentSeenAt)
	assert.Equal(t, AgentStateHealthy, w.AgentState)
	assert.True(t, f.kube.has("crd"))
	assert.Equal(t, k8s.PiNodePhaseHealthy, f.kube.piNodes["worker"].Phase)
	assert.True(t, f.kube.piNodes["worker"].AgentReachable)
}

func TestWatcher_SilentAgentGetsGraceThenIsRemoved(t *testing.T) {
	f := newLifeFixture(t)
	f.check() // everyone answers
	f.agent.setDown("worker", true)

	f.advance(testGrace - time.Minute)
	f.check()
	w := f.node(t, f.worker.ID)
	assert.Equal(t, AgentStateUnreachable, w.AgentState)
	require.NotNil(t, w.ClusterID, "still inside the grace period")
	assert.Equal(t, k8s.PiNodePhaseUnreachable, f.kube.piNodes["worker"].Phase)
	assert.NotNil(t, f.kube.piNodes["worker"].RemoveAfter)

	f.advance(2 * time.Minute)
	f.check()
	w = f.node(t, f.worker.ID)
	assert.Nil(t, w.ClusterID, "unlinked so it can join a cluster again")
	assert.Equal(t, models.NodeStatusDiscovered, w.Status)
	assert.Empty(t, w.NodeName)
	assert.True(t, w.K3sCleanupPending, "K3s is still on the machine")
	for _, call := range []string{"drain worker", "delete worker", "delete-pinode worker"} {
		assert.True(t, f.kube.has(call), call)
	}
	assert.False(t, f.kube.has("delete master"))
}

func TestWatcher_UpgradeModeProtectsTheNode(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	_, err := f.life.StartMaintenance(f.worker.ID, 30*time.Minute)
	require.NoError(t, err)
	f.agent.setDown("worker", true)

	// Well past the grace period, but inside upgrade mode.
	f.advance(25 * time.Minute)
	f.check()
	w := f.node(t, f.worker.ID)
	require.NotNil(t, w.ClusterID)
	assert.Equal(t, AgentStateUpgrading, w.AgentState)
	assert.Equal(t, k8s.PiNodePhaseUpgrading, f.kube.piNodes["worker"].Phase)

	// Upgrade mode runs out; the grace period starts from then, not from before.
	f.advance(6 * time.Minute)
	f.check()
	require.NotNil(t, f.node(t, f.worker.ID).ClusterID, "grace counts from the end of upgrade mode")
	f.advance(testGrace)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID)
}

func TestWatcher_AgentBackAfterUpgradeKeepsTheNode(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	_, err := f.life.StartMaintenance(f.worker.ID, 15*time.Minute)
	require.NoError(t, err)
	f.agent.setDown("worker", true)
	f.advance(5 * time.Minute)
	f.check()

	f.agent.setDown("worker", false)
	f.advance(time.Minute)
	f.check()
	require.NoError(t, f.life.EndMaintenance(f.worker.ID))
	f.check()
	w := f.node(t, f.worker.ID)
	assert.Nil(t, w.MaintenanceUntil)
	assert.Equal(t, AgentStateHealthy, w.AgentState)
	assert.NotNil(t, w.ClusterID)
}

func TestWatcher_NeverRemovesServersOrActsWhenNobodyAnswers(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.setDown("master", true)
	f.advance(testGrace + time.Minute)
	f.check()
	m := f.node(t, f.master.ID)
	assert.NotNil(t, m.ClusterID, "servers are never removed automatically")
	assert.Equal(t, AgentStateUnreachable, m.AgentState)
	assert.Contains(t, f.kube.piNodes["master"].Message, "not removed automatically")

	// Everything silent at once points at this machine's network.
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
}

func TestWatcher_NodeSeenForTheFirstTimeSilentStartsItsClockNow(t *testing.T) {
	f := newLifeFixture(t)
	f.agent.setDown("worker", true)
	f.check() // controller has never heard from anyone, worker included... but master answers
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
	require.NotNil(t, f.node(t, f.worker.ID).AgentSeenAt)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID)
}

func TestWatcher_ReturningNodeHasK3sCleanedUp(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	require.True(t, f.node(t, f.worker.ID).K3sCleanupPending)

	f.agent.setDown("worker", false)
	f.check()
	assert.Contains(t, f.agent.removed, "worker")
	assert.True(t, f.node(t, f.worker.ID).K3sCleanupPending, "an accepted uninstall is not a finished one")
	f.check()
	assert.False(t, f.node(t, f.worker.ID).K3sCleanupPending, "cleared once K3s reports gone")
}

func TestWatcher_ReAddedNodeKeepsItsNewK3s(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	require.True(t, f.node(t, f.worker.ID).K3sCleanupPending)

	// The admin adds the node back before the watcher sees it return.
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Update("cluster_id", f.cluster.ID).Error)
	f.agent.setDown("worker", false)
	f.check()
	assert.Empty(t, f.agent.removed, "the new K3s is not uninstalled")
	assert.False(t, f.node(t, f.worker.ID).K3sCleanupPending)
}

func TestWatcher_RefusedByAgentIsNotSilence(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.mu.Lock()
	f.agent.rejected["worker"] = true
	f.agent.mu.Unlock()
	f.advance(testGrace * 3)
	f.check()
	f.advance(testGrace * 3)
	f.check()
	w := f.node(t, f.worker.ID)
	assert.NotNil(t, w.ClusterID, "a rotated token must not remove a running worker")
	assert.Equal(t, AgentStateRejected, w.AgentState)
	assert.Empty(t, f.agent.removed)
}

func TestWatcher_KubernetesStillReadyMeansNoRemoval(t *testing.T) {
	f := newLifeFixture(t)
	f.kube.ready = map[string]bool{"worker": true}
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "a blocked agent port alone does not remove a Ready node")

	f.kube.ready = nil
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID, "once Kubernetes also sees it down it goes")
}

func TestWatcher_KubernetesUnaskableMeansNoRemoval(t *testing.T) {
	f := newLifeFixture(t)
	f.kube.readyErr = errors.New("apiserver down")
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
}

func TestWatcher_AtMostOneRemovalPerPass(t *testing.T) {
	f := newLifeFixture(t)
	w2 := f.addNode(t, "worker2", "10.0.0.12", models.NodeRoleWorker)
	f.check()
	f.agent.setDown("worker", true)
	f.agent.setDown("worker2", true)
	f.advance(testGrace + time.Minute)
	f.check()
	gone := 0
	for _, id := range []uint{f.worker.ID, w2.ID} {
		if f.node(t, id).ClusterID == nil {
			gone++
		}
	}
	assert.Equal(t, 1, gone)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID)
	assert.Nil(t, f.node(t, w2.ID).ClusterID, "the next pass takes the other")
}

func TestWatcher_OnlyThisMachinesAgentAnsweringRemovesNobody(t *testing.T) {
	f := newLifeFixture(t)
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.master.ID).Update("ip_address", "127.0.0.1").Error)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "the local agent answering says nothing about the LAN")
}

func TestLifecycle_UninstallRemovesNodeEverywhere(t *testing.T) {
	f := newLifeFixture(t)
	require.NoError(t, f.life.Uninstall(context.Background(), f.worker.ID))

	assert.True(t, f.kube.has("drain worker"))
	assert.True(t, f.kube.has("delete worker"))
	assert.Contains(t, f.agent.removed, "worker", "K3s is removed through the agent")
	var n models.Node
	assert.ErrorIs(t, f.db.DB().First(&n, f.worker.ID).Error, gorm.ErrRecordNotFound)
}

func TestLifecycle_UninstallOfAServerIsRefused(t *testing.T) {
	f := newLifeFixture(t)
	err := f.life.Uninstall(context.Background(), f.master.ID)
	require.ErrorIs(t, err, ErrConflict)
	assert.NotNil(t, f.node(t, f.master.ID).ClusterID)
	assert.False(t, f.kube.has("delete master"))
}

func TestLifecycle_AuthenticateAndBounds(t *testing.T) {
	f := newLifeFixture(t)
	n, err := f.life.Authenticate("worker", "tok-worker")
	require.NoError(t, err)
	assert.Equal(t, f.worker.ID, n.ID)
	for _, bad := range [][2]string{{"worker", "nope"}, {"worker", ""}, {"ghost", "tok-worker"}, {"", "tok-worker"}} {
		_, err := f.life.Authenticate(bad[0], bad[1])
		assert.ErrorIs(t, err, ErrUnauthorized, bad)
	}
	_, err = f.life.StartMaintenance(f.worker.ID, time.Second)
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = f.life.StartMaintenance(f.worker.ID, 48*time.Hour)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestDeprovisionDeletesTheKubernetesNode(t *testing.T) {
	f := newLifeFixture(t)
	nodes := NewNodeService(f.db, logger.Default())
	nodes.SetK3s(f.k3s)
	require.NoError(t, nodes.Deprovision(f.worker.ID))
	f.k3s.Wait()
	assert.True(t, f.kube.has("delete worker"))
	assert.Contains(t, f.agent.removed, "worker")
}

func TestClusterDeleteUnlinksNodesAndStopsK3s(t *testing.T) {
	f := newLifeFixture(t)
	clusters := NewClusterService(f.db, logger.Default())
	clusters.SetTeardown(f.k3s)
	require.NoError(t, clusters.Delete(f.cluster.ID))
	f.k3s.Wait()

	for _, n := range []*models.Node{f.master, f.worker} {
		got := f.node(t, n.ID)
		assert.Nil(t, got.ClusterID, n.Name)
		assert.Equal(t, models.NodeStatusDiscovered, got.Status)
	}
	assert.ElementsMatch(t, []string{"master", "worker"}, f.agent.removed, "servers too")
}

func TestWatcher_UnknownKubernetesNameMeansNoRemoval(t *testing.T) {
	f := newLifeFixture(t)
	// Kubernetes knows the worker under its hostname; the controller never recorded it.
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Update("node_name", "").Error)
	f.kube.ready = map[string]bool{"worker-hostname": true}
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
}

// The lab case: a node without a battery clock boots reading a date two weeks old, and the clock is stepped to the
// right date five minutes later. The agents look silent for two weeks, but only five minutes have passed.
func TestWatcher_AClockStepNeverCountsAsSilence(t *testing.T) {
	f := newLifeFixture(t)
	f.skew = -14 * 24 * time.Hour // booted on December 6 instead of December 20
	f.check()
	f.agent.setDown("worker", true) // and its kubelet is NotReady too (the fake reports every node NotReady)

	f.advance(5 * time.Minute)
	f.skew = 0 // the clock steps forward by two weeks
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "the step is not silence")
	assert.Empty(t, f.agent.removed)

	f.advance(testGrace / 2)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "the grace period started again at the step")

	f.advance(testGrace)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID, "a node that stays silent after that is still removed")
}

// A saved last-seen time says nothing after a restart: the controller counts the silence it has seen itself.
func TestWatcher_ARestartedControllerIgnoresTheSavedLastSeenTime(t *testing.T) {
	f := newLifeFixture(t)
	old := f.clock.Add(-30 * 24 * time.Hour)
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Update("agent_seen_at", old).Error)
	f.agent.setDown("worker", true)

	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "a month-old stamp is not a month of silence")
	f.advance(testGrace - time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
	f.advance(2 * time.Minute)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID, "the silence this controller has seen does count")
}

// A watcher that did not run for a long time (stopped, starved, the machine slept) cannot say how long an agent was
// silent, so it counts again from the next pass.
func TestWatcher_AGapBetweenPassesRestartsTheGracePeriod(t *testing.T) {
	f := newLifeFixture(t)
	f.watcher.interval = 30 * time.Second
	f.check()
	f.agent.setDown("worker", true)

	f.advance(testGrace + time.Minute) // one pass, long after the last
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "the gap is not silence")
	f.advance(time.Minute)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
}

// Becoming the leader (or a restart) starts every grace period too.
func TestWatcher_ANewLeaderCountsOnlyWhatItHasSeen(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	open := false
	f.watcher.SetGate(func() bool { return open })
	f.check()
	open = true
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "a new leader waits a full grace period")
	f.advance(testGrace + time.Minute)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID)
}

// A pass that itself takes longer than the gap limit (a removal waits for the cluster) is not a gap: the grace
// periods keep counting, and a dead worker is still removed.
func TestWatcher_ASlowPassIsNotAGap(t *testing.T) {
	f := newLifeFixture(t)
	f.watcher.interval = 30 * time.Second
	f.check()
	f.agent.setDown("worker", true)

	slow := false
	f.kube.onSync = func() {
		if !slow {
			slow = true
			f.advance(2 * time.Minute) // longer than three intervals
		}
	}
	removed := false
	for i := 0; i < 10 && !removed; i++ {
		f.advance(30 * time.Second)
		slow = false
		f.check()
		removed = f.node(t, f.worker.ID).ClusterID == nil
	}
	assert.True(t, removed, "passes that each take two minutes do not keep restarting the grace period")
}

func TestProbeFailureIsNotedOncePerReasonAndClearsWhenTheAgentAnswers(t *testing.T) {
	w := &AgentWatcher{logger: logger.Default()}
	n := &models.Node{ID: 4, Name: "pi-4", IPAddress: "10.0.0.4"}

	w.noteProbeFailure(n, errors.New("dial: connection refused"))
	assert.Equal(t, "dial: connection refused", w.lastProbeErr[4], "the reason is kept so the log says it once")
	w.noteProbeFailure(n, errors.New("dial: connection refused"))
	assert.Len(t, w.lastProbeErr, 1)
	w.noteProbeFailure(n, errors.New("deadline exceeded"))
	assert.Equal(t, "deadline exceeded", w.lastProbeErr[4], "a different reason is noted again")
	w.noteProbeFailure(n, nil)
	assert.Empty(t, w.lastProbeErr, "an agent that answers again is forgotten")
	w.noteProbeFailure(n, nil) // nothing to clear: must not panic
}
