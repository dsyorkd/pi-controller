package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// applyingReplicator applies every command straight to one database, as the
// fleet's log does on each node, one at a time.
type applyingReplicator struct {
	mu    sync.Mutex
	store replicated.MultiStore
}

func newApplying(db *gorm.DB) *applyingReplicator {
	return &applyingReplicator{store: replicated.NewMultiStore(db)}
}

func (a *applyingReplicator) Replicate(cmd replicated.Command) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cmd.Now.IsZero() {
		cmd.Now = time.Now().UTC()
	}
	return a.store.Apply(cmd)
}

// countingAgent counts installs.
type countingAgent struct {
	*lifeAgent
	installs atomic.Int32
}

func (a *countingAgent) InstallK3s(context.Context, *models.Node, *pb.InstallK3SRequest) error {
	a.installs.Add(1)
	return nil
}

type leaseFixture struct {
	*lifeFixture
	agent *countingAgent
	repl  *applyingReplicator
	k3s   *K3sService
	other string
}

func newLeaseFixture(t *testing.T) *leaseFixture {
	t.Helper()
	f := newLifeFixture(t)
	f.k3s.Close()
	ag := &countingAgent{lifeAgent: f.agent}
	k := NewK3sService(f.db, f.k3s.logger, ag)
	k.pollInterval = time.Millisecond
	t.Cleanup(k.Close)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("node_token", "tok").Error)
	f.cluster.NodeToken = "tok"
	repl := newApplying(f.db.DB())
	k.SetReplicator(repl)
	return &leaseFixture{lifeFixture: f, agent: ag, repl: repl, k3s: k, other: "the-other-node"}
}

func (f *leaseFixture) plan(t *testing.T) models.PlannedNode {
	t.Helper()
	n := f.addNode(t, "extra", "10.0.0.12", models.NodeRoleWorker)
	require.NoError(t, f.db.DB().Model(n).Updates(map[string]interface{}{"cluster_id": nil, "status": models.NodeStatusDiscovered}).Error)
	return models.PlannedNode{NodeID: n.ID, Role: models.NodeRoleWorker}
}

func (f *leaseFixture) holdByOther(t *testing.T, key string) {
	t.Helper()
	require.NoError(t, claimLease(f.repl, key, f.other, time.Hour))
}

func TestAPlannedNodeIsNotStartedWhenThisNodeIsNotTheLeader(t *testing.T) {
	f := newLeaseFixture(t)
	p := f.plan(t)
	f.k3s.SetGate(func() bool { return false })
	assert.Equal(t, joinStopped, f.k3s.joinOne(f.cluster, p))
	assert.Zero(t, f.agent.installs.Load())
}

func TestAPlannedNodeAnotherNodeIsStartingIsLeftAlone(t *testing.T) {
	f := newLeaseFixture(t)
	p := f.plan(t)
	f.holdByOther(t, f.k3s.nodeLeaseKey("start", p.NodeID))
	assert.Equal(t, joinStopped, f.k3s.joinOne(f.cluster, p))
	assert.Zero(t, f.agent.installs.Load(), "the node is not started twice")
}

func TestAPlannedNodeAnEarlierLeaderStartedIsNotStartedAgain(t *testing.T) {
	f := newLeaseFixture(t)
	p := f.plan(t)
	require.NoError(t, putSetting(f.db.DB(), f.repl, f.k3s.startedKey(f.cluster.ID, p.NodeID), "1"))
	assert.Equal(t, joinStarted, f.k3s.joinOne(f.cluster, p))
	assert.Zero(t, f.agent.installs.Load())
}

// Losing the lead between taking the claim and calling the agent stops the start
// and gives the claim back.
func TestLosingTheLeadBeforeTheAgentCallStopsTheStart(t *testing.T) {
	f := newLeaseFixture(t)
	p := f.plan(t)
	var calls atomic.Int32
	f.k3s.SetGate(func() bool { return calls.Add(1) <= 2 }) // open for the first checks, then closed
	assert.Equal(t, joinStopped, f.k3s.joinOne(f.cluster, p))
	assert.Zero(t, f.agent.installs.Load())
	require.NoError(t, claimLease(f.repl, f.k3s.nodeLeaseKey("start", p.NodeID), f.other, time.Minute), "the claim was given back")
}

func TestAStartedNodeIsRecordedAndTheClaimGivenBack(t *testing.T) {
	f := newLeaseFixture(t)
	p := f.plan(t)
	assert.Equal(t, joinStarted, f.k3s.joinOne(f.cluster, p))
	assert.EqualValues(t, 1, f.agent.installs.Load())
	_, ok := settingValue(t, f.db, f.k3s.startedKey(f.cluster.ID, p.NodeID))
	assert.True(t, ok, "later leaders can see it was started")
	require.NoError(t, claimLease(f.repl, f.k3s.nodeLeaseKey("start", p.NodeID), f.other, time.Minute))
}

func TestOnlyOneNodeWatchesAnInstall(t *testing.T) {
	f := newLeaseFixture(t)
	key := f.k3s.clusterLeaseKey("watch", f.cluster.ID)
	f.holdByOther(t, key)
	started := f.k3s.watchLeased(key, func(context.Context) { t.Error("must not run") })
	assert.False(t, started, "a follower's install is not taken over while its lease is live")
}

func TestAnInstallWhoseWatcherDiedIsTakenOverWhenItsLeaseRunsOut(t *testing.T) {
	f := newLeaseFixture(t)
	key := f.k3s.clusterLeaseKey("watch", f.cluster.ID)
	require.NoError(t, claimLease(f.repl, key, f.other, -time.Minute)) // already ran out
	ran := make(chan struct{})
	require.True(t, f.k3s.watchLeased(key, func(context.Context) { close(ran) }))
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("the watcher did not start")
	}
}

func TestTheSameInstallIsNotWatchedTwiceOnOneNode(t *testing.T) {
	f := newLeaseFixture(t)
	release := make(chan struct{})
	require.True(t, f.k3s.watchLeased("k3s.watch.x", func(context.Context) { <-release }))
	assert.False(t, f.k3s.watchLeased("k3s.watch.x", func(context.Context) {}))
	close(release)
}

func TestALostLeaseStopsTheWatcher(t *testing.T) {
	f := newLeaseFixture(t)
	old := leaseRenewEvery
	leaseRenewEvery = 20 * time.Millisecond
	t.Cleanup(func() { leaseRenewEvery = old })
	key := "k3s.watch.lost"
	stopped := make(chan struct{})
	require.True(t, f.k3s.watchLeased(key, func(ctx context.Context) { <-ctx.Done(); close(stopped) }))
	// Another node takes the lease after it ran out here.
	f.repl.mu.Lock()
	require.NoError(t, f.db.DB().Model(&models.Setting{}).Where("key = ?", key).
		Update("value", replicated.ClaimValue(f.other, time.Now().Add(time.Hour))).Error)
	f.repl.mu.Unlock()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the watcher kept running after another node took its lease")
	}
}

func TestTheLeaderLooksForUnwatchedInstallsAgainAndAgain(t *testing.T) {
	var leader atomic.Bool
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	whileLeader(ctx, leader.Load, 5*time.Millisecond, func() { n.Add(1) })
	time.Sleep(40 * time.Millisecond)
	assert.Zero(t, n.Load(), "a follower resumes nothing")
	leader.Store(true)
	assert.Eventually(t, func() bool { return n.Load() >= 3 }, time.Second, 5*time.Millisecond, "the leader repeats it")
}

func TestARestartedFollowersInstallIsPickedUpByTheLeader(t *testing.T) {
	f := newLeaseFixture(t)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("status", models.ClusterStatusProvisioning).Error)
	// The follower that started the install held the lease; it restarted and is gone.
	require.NoError(t, claimLease(f.repl, f.k3s.clusterLeaseKey("watch", f.cluster.ID), f.other, -time.Second))
	f.k3s.SetGate(func() bool { return true })
	f.k3s.Resume()
	assert.Eventually(t, func() bool {
		v, ok := settingValue(t, f.db, f.k3s.clusterLeaseKey("watch", f.cluster.ID))
		return !ok || v == "" || !contains(v, f.other)
	}, 2*time.Second, 10*time.Millisecond, "the leader took the install over")
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
