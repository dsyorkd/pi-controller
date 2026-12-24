package services

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
