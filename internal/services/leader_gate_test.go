package services

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestANilGateIsOpen(t *testing.T) {
	var g LeaderGate
	assert.True(t, g.Open())
}

func TestWithoutAGateTheWorkRunsOnceAtOnce(t *testing.T) {
	var n int32
	onLeadership(context.Background(), nil, time.Millisecond, func() { atomic.AddInt32(&n, 1) })
	assert.EqualValues(t, 1, atomic.LoadInt32(&n))
}

// A follower does nothing; the work starts when the node becomes the leader,
// and starts again only after it lost the lead and won it back.
func TestTheWorkRunsOnlyWhileAndWhenThisNodeBecomesLeader(t *testing.T) {
	var leader atomic.Bool
	var n int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onLeadership(ctx, leader.Load, 5*time.Millisecond, func() { atomic.AddInt32(&n, 1) })

	time.Sleep(60 * time.Millisecond)
	assert.EqualValues(t, 0, atomic.LoadInt32(&n), "a follower resumes nothing")

	leader.Store(true)
	assert.Eventually(t, func() bool { return atomic.LoadInt32(&n) == 1 }, time.Second, 5*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	assert.EqualValues(t, 1, atomic.LoadInt32(&n), "staying leader does not resume again")

	leader.Store(false)
	time.Sleep(30 * time.Millisecond)
	leader.Store(true)
	assert.Eventually(t, func() bool { return atomic.LoadInt32(&n) == 2 }, time.Second, 5*time.Millisecond)
}

func TestAWatcherOnAFollowerRemovesNobody(t *testing.T) {
	f := newLifeFixture(t)
	f.watcher.SetGate(func() bool { return false })
	f.agent.setDown(f.worker.Name, true)
	f.check()
	f.advance(2 * testGrace)
	f.check()
	assert.Empty(t, f.agent.removed)
	assert.Nil(t, f.node(t, f.worker.ID).AgentSeenAt, "a follower does not even probe")
}

// A node that just became the leader has only old records of the agents it was
// not watching, so it must not take a node out because of them.
func TestANewLeaderWaitsAGracePeriodBeforeRemovingAnyone(t *testing.T) {
	f := newLifeFixture(t)
	leader := true
	f.watcher.SetGate(func() bool { return leader })
	f.check() // everyone answers while this node leads
	f.agent.setDown("worker", true)

	leader = false
	f.check()
	f.advance(3 * testGrace) // another node leads for a long time
	leader = true
	f.check() // takes over: the worker's last answer is long ago
	require.NotNil(t, f.node(t, f.worker.ID).ClusterID, "its old silence is not this node's evidence")

	f.advance(testGrace - time.Minute)
	f.check()
	require.NotNil(t, f.node(t, f.worker.ID).ClusterID, "still inside the new grace period")

	f.advance(2 * time.Minute)
	f.check()
	assert.Nil(t, f.node(t, f.worker.ID).ClusterID, "a full grace period of its own silence removes it")
}

// Upgrade mode set on another serving node protects the node here too.
func TestUpgradeModeSetOnAnotherNodeProtectsTheNode(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Update("mac_address", "aa:bb:cc:dd:ee:01").Error)
	until := f.clock.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	require.NoError(t, f.db.DB().Create(&models.Setting{Key: maintenanceKeyPrefix + "aa:bb:cc:dd:ee:01", Value: until}).Error)

	f.agent.setDown("worker", true)
	f.advance(3 * testGrace)
	f.check()
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID, "a node in upgrade mode is kept")
}
