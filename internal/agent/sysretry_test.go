package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// brokenNM makes every "nmcli connection modify" fail, as when the profile is gone or NetworkManager is down.
func brokenNM(e sysEnv) sysEnv {
	b := e
	inner := e.run
	b.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "nmcli" && len(args) > 1 && args[0] == "connection" && args[1] == "modify" {
			return []byte("Error: NetworkManager is not running"), errors.New("exit status 8")
		}
		return inner(ctx, name, args...)
	}
	return b
}

func stuckChange(t *testing.T) (*changes, sysEnv, string, *nmFake) {
	e, f := nmNode(t)
	c := newChanges(t)
	oldR, oldG := revertRetry, revertGiveUp
	revertRetry, revertGiveUp = 10*time.Millisecond, 80*time.Millisecond
	t.Cleanup(func() { revertRetry, revertGiveUp = oldR, oldG })
	st, err := c.apply(context.Background(), e, dnsChangeReq("9.9.9.9"), 60)
	require.NoError(t, err)
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(brokenNM(e), c.find(st.ChangeId), "it was not confirmed in time, so it was rolled back", changeReverted)
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g.State == changeFailed }, 5*time.Second, 10*time.Millisecond)
	return c, e, st.ChangeId, f
}

func TestAFailedRollBackCanBeTriedAgainAndThenFinishes(t *testing.T) {
	c, e, id, f := stuckChange(t)
	g, _ := c.get(e, id)
	assert.True(t, g.CanRetryRollback, "the node says it can be tried again")
	require.Contains(t, f.profiles["eth0"].v.DNS, "9.9.9.9", "the node is still on the new setting")

	st, err := c.retryRollback(e, id)
	require.NoError(t, err)
	assert.Equal(t, changeReverting, st.State)
	assert.False(t, st.CanRetryRollback)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeReverted }, 5*time.Second, 10*time.Millisecond)
	g, _ = c.get(e, id)
	assert.False(t, g.CanRetryRollback)
	assert.NotContains(t, f.profiles["eth0"].v.DNS, "9.9.9.9", "the old setting is back")
	assert.Empty(t, c.inFlight())
}

func TestARollBackThatFailsAgainCanBeTriedYetAgain(t *testing.T) {
	c, e, id, _ := stuckChange(t)
	// The retry runs against the real environment given to it; here that one is still broken.
	_, err := c.retryRollback(brokenNM(e), id)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeFailed && g.CanRetryRollback }, 5*time.Second, 10*time.Millisecond)
	_, err = c.retryRollback(e, id)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g.State == changeReverted }, 5*time.Second, 10*time.Millisecond)
}

func TestOnlyAStuckRollBackCanBeTriedAgain(t *testing.T) {
	e, _ := nmNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, dnsChangeReq("9.9.9.9"), 60)
	require.NoError(t, err)
	_, err = c.retryRollback(e, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a change waiting for its confirmation")
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	_, err = c.retryRollback(e, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a change that was kept")
	_, err = c.retryRollback(e, "nope")
	assert.Equal(t, codes.NotFound, code(err))
}

func TestARetryWaitsWhileAnotherChangeIsInFlight(t *testing.T) {
	c, e, id, _ := stuckChange(t)
	_, err := c.apply(context.Background(), e, dnsChangeReq("1.1.1.1"), 60)
	require.NoError(t, err)
	_, err = c.retryRollback(e, id)
	assert.Equal(t, codes.FailedPrecondition, code(err))
}
