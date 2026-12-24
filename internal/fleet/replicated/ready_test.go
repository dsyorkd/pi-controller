package replicated

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoReplicationIsAlwaysCaughtUp(t *testing.T) {
	var n *Node
	assert.True(t, n.CaughtUp())
}

func TestCaughtUpDecision(t *testing.T) {
	grace := noLeaderGrace
	t.Run("behind the committed log is not caught up", func(t *testing.T) {
		assert.False(t, caughtUp(true, 10, 7, time.Hour))
	})
	t.Run("level with the committed log is caught up", func(t *testing.T) {
		assert.True(t, caughtUp(true, 10, 10, 0))
	})
	t.Run("no leader just after start is held back", func(t *testing.T) {
		assert.False(t, caughtUp(false, 0, 0, grace/2))
	})
	t.Run("no leader for a long time still answers, so nobody is locked out", func(t *testing.T) {
		assert.True(t, caughtUp(false, 0, 0, grace))
	})
}

// A one-node group (what `pi fleet recover` leaves) becomes caught up by itself.
func TestAOneNodeGroupBecomesCaughtUp(t *testing.T) {
	m := newMember(t, "solo", "127.0.0.1:18830", true)
	waitLeader(t, m)
	require.Eventually(t, m.node.CaughtUp, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, m.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second))
	assert.True(t, m.node.CaughtUp())
}

// A follower that has not seen the leader's commit index is not caught up, and
// is once it has applied it.
func TestAFollowerIsCaughtUpOnceItHasAppliedWhatWasCommitted(t *testing.T) {
	a, b, c := threeNodes(t, 18840)
	leader := waitLeader(t, a, b, c)
	require.NoError(t, leader.node.Apply(Command{Type: CmdSetSetting, Key: "x", Value: "1"}, 5*time.Second))
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, m.node.CaughtUp, 10*time.Second, 50*time.Millisecond)
	}
}
