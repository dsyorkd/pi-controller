package services

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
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
	whileLeader(context.Background(), nil, time.Millisecond, func() { atomic.AddInt32(&n, 1) })
	assert.EqualValues(t, 1, atomic.LoadInt32(&n))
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

// Losing the lead during a pass stops the removal that was about to happen.
func TestAWatcherThatLosesTheLeadMidPassRemovesNobody(t *testing.T) {
	f := newLifeFixture(t)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(2 * testGrace)
	var calls atomic.Int32
	f.watcher.SetGate(func() bool { return calls.Add(1) <= 1 }) // open when the pass starts, closed after
	f.watcher.openedAt = time.Time{}
	f.check()
	assert.Empty(t, f.agent.removed)
	assert.NotNil(t, f.node(t, f.worker.ID).ClusterID)
}

// The note that K3s is still to be removed from a node survives a change of
// leader: the new one reads it from the fleet, not from the old leader's row.
func TestACleanupPendingOnTheOldLeaderIsFinishedByTheNewOne(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	f.k3s.SetReplicator(repl)
	f.watcher.SetReplicator(repl)
	f.check()
	f.agent.setDown("worker", true)
	f.advance(testGrace + time.Minute)
	f.check() // removes the worker while its agent is away
	key := cleanupKey(f.worker.MACAddress)
	_, shared := settingValue(t, f.db, key)
	require.True(t, shared, "the fleet knows K3s is still on the node")

	// A different node leads now: its own row never had the flag.
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Update("k3s_cleanup_pending", false).Error)
	f.agent.setDown("worker", false)
	f.check()
	assert.Contains(t, f.agent.removed, "worker", "the new leader removes K3s from the returned node")
	f.check()
	_, shared = settingValue(t, f.db, key)
	assert.False(t, shared, "and the note is cleared once K3s is gone")
}

// A note that K3s is to be removed does not live forever: an old one, or one
// from before the machine was enrolled again, must not remove what its owner
// installed since.
func TestAnOldCleanupNoteNeverRemovesK3s(t *testing.T) {
	for name, tc := range map[string]struct {
		stamp   func() time.Time
		created func() time.Time
	}{
		"expired": {
			stamp:   func() time.Time { return time.Now().Add(-cleanupMaxAge - time.Hour) },
			created: func() time.Time { return time.Now().Add(-90 * 24 * time.Hour) },
		},
		"the machine was enrolled again after the note was written": {
			stamp:   func() time.Time { return time.Now().Add(-2 * time.Hour) },
			created: func() time.Time { return time.Now().Add(-time.Hour) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifeFixture(t)
			repl := raftOn(t, f.db)
			f.k3s.SetReplicator(repl)
			f.watcher.SetReplicator(repl)
			require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.worker.ID).Updates(map[string]interface{}{
				"cluster_id": nil, "k3s_cleanup_pending": false, "created_at": tc.created(),
			}).Error)
			key := cleanupKey(f.worker.MACAddress)
			require.NoError(t, putSetting(f.db.DB(), repl, key, tc.stamp().UTC().Format(time.RFC3339)))
			f.check()
			assert.Empty(t, f.agent.removed, "K3s is left alone")
			_, ok := settingValue(t, f.db, key)
			assert.False(t, ok, "and the stale note is dropped")
		})
	}
}

func TestRemovingANodeDropsItsCleanupNote(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	nodes := NewNodeService(f.db, logger.Default())
	nodes.SetReplicator(repl)
	key := cleanupKey(f.worker.MACAddress)
	require.NoError(t, putSetting(f.db.DB(), repl, key, time.Now().UTC().Format(time.RFC3339)))
	require.NoError(t, nodes.Delete(f.worker.ID))
	_, ok := settingValue(t, f.db, key)
	assert.False(t, ok)
}
