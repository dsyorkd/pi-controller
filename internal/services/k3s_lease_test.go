package services

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

var leasePort atomic.Int32

func init() { leasePort.Store(18980) }

// raftOn starts a one-node Raft group over db, as a leader would run it.
func raftOn(t *testing.T, db *storage.Database) Replicator {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", leasePort.Add(2))
	n, err := replicated.Start(replicated.Config{
		ID: "a", Addr: addr, DataDir: filepath.Join(t.TempDir(), "raft"),
		Store: replicated.NewMultiStore(db.DB()), Bootstrap: true, Fast: true, PlaintextForTests: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	require.Eventually(t, n.IsLeader, 5*time.Second, 20*time.Millisecond)
	return RaftReplicator{Node: n}
}

// skewed stamps every command with a clock that is hours off, as a small board
// does before its time is set.
type skewed struct {
	Replicator
	by time.Duration
}

func (s skewed) Replicate(cmd replicated.Command) error {
	cmd.Now = time.Now().Add(s.by).UTC()
	return s.Replicator.Replicate(cmd)
}

// flaky lets the first calls through and then fails, as a network split does.
type flaky struct {
	Replicator
	okCalls atomic.Int32
}

func (f *flaky) Replicate(cmd replicated.Command) error {
	if f.okCalls.Add(-1) < 0 {
		return errors.New("the network is split")
	}
	return f.Replicator.Replicate(cmd)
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
	repl  Replicator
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
	repl := raftOn(t, f.db)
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
	require.NoError(t, claimLease(f.repl, key, f.other, 50*time.Millisecond))
	time.Sleep(120 * time.Millisecond) // nobody renews it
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
	// Another node holds the lease from now on.
	require.NoError(t, f.db.DB().Model(&models.Setting{}).Where("key = ?", key).
		Update("value", replicated.ClaimValue(f.other, time.Hour, "x")).Error)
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
	require.NoError(t, claimLease(f.repl, f.k3s.clusterLeaseKey("watch", f.cluster.ID), f.other, 50*time.Millisecond))
	time.Sleep(120 * time.Millisecond)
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

func TestAHolderStopsWhenItCannotRenewForAWholeLeaseLessOneRenewal(t *testing.T) {
	f := newLeaseFixture(t)
	old := leaseRenewEvery
	// Long enough that a busy CI machine's scheduling delay (it was seen to be over 100ms) cannot reach the lease's
	// end: the holder is due to stop after two renewals' time, with a whole renewal's time to spare before the lease runs out.
	leaseRenewEvery = 300 * time.Millisecond
	t.Cleanup(func() { leaseRenewEvery = old })
	fl := &flaky{Replicator: f.repl}
	fl.okCalls.Store(1) // taking the lease works; every renewal after fails
	f.k3s.SetReplicator(fl)
	stopped := make(chan time.Time, 1)
	begun := time.Now()
	require.True(t, f.k3s.watchLeased("k3s.watch.split", func(ctx context.Context) { <-ctx.Done(); stopped <- time.Now() }))
	select {
	case at := <-stopped:
		assert.GreaterOrEqual(t, at.Sub(begun), leaseTTL()-leaseRenewEvery-10*time.Millisecond, "it did not give up at the first failed renewal")
		assert.Less(t, at.Sub(begun), leaseTTL(), "and it stopped before the lease ran out, so no other node works beside it")
	case <-time.After(5 * time.Second):
		t.Fatal("the holder kept working although it could not renew")
	}
}

// A node whose clock is hours off neither steals a live lease nor loses its own.
func TestANodeWithAWrongClockNeitherStealsNorLosesALease(t *testing.T) {
	f := newLeaseFixture(t)
	for _, by := range []time.Duration{-6 * time.Hour, 6 * time.Hour} {
		wrong := skewed{Replicator: f.repl, by: by}
		key := fmt.Sprintf("k3s.watch.skew%s", by)
		require.NoError(t, claimLease(f.repl, key, f.other, time.Hour))
		assert.ErrorIs(t, claimLease(wrong, key, "the-board", time.Hour), ErrClaimed, "clock %s off: a live lease is not stolen", by)

		own := key + ".own"
		require.NoError(t, claimLease(wrong, own, "the-board", time.Hour))
		require.NoError(t, claimLease(wrong, own, "the-board", time.Hour), "clock %s off: its own lease is renewed", by)
		assert.ErrorIs(t, claimLease(f.repl, own, f.other, time.Hour), ErrClaimed, "and still held against others")
	}
}
