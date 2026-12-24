package replicated

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func claim(m MultiStore, key, owner string, ttl time.Duration, now time.Time) error {
	return m.Apply(Command{Type: CmdClaimSetting, Key: key, Value: ClaimValue(owner, now.Add(ttl)), Now: now})
}

func TestAClaimIsHeldUntilItRunsOutOrItsOwnerRenewsIt(t *testing.T) {
	m := newMember(t, "n1", "127.0.0.1:18930", true)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	require.NoError(t, claim(m.store, "k", "a", time.Minute, now))
	assert.ErrorIs(t, claim(m.store, "k", "b", time.Minute, now.Add(30*time.Second)), ErrClaimed, "b waits while a holds it")
	require.NoError(t, claim(m.store, "k", "a", time.Minute, now.Add(30*time.Second)), "a renews")
	assert.ErrorIs(t, claim(m.store, "k", "b", time.Minute, now.Add(80*time.Second)), ErrClaimed, "the renewal moved the deadline")
	require.NoError(t, claim(m.store, "k", "b", time.Minute, now.Add(91*time.Second)), "a lease that ran out can be taken")
	assert.ErrorIs(t, claim(m.store, "k", "a", time.Minute, now.Add(92*time.Second)), ErrClaimed)
}

func TestAClaimNeedsAnOwnerADeadlineAndATime(t *testing.T) {
	m := newMember(t, "n1", "127.0.0.1:18932", true)
	assert.Error(t, m.store.Apply(Command{Type: CmdClaimSetting, Key: "k", Value: "nobody", Now: time.Now()}))
	assert.Error(t, m.store.Apply(Command{Type: CmdClaimSetting, Key: "k", Value: ClaimValue("a", time.Now())}))
}

// Of two nodes claiming the same key through the log, one wins on every node.
func TestTwoNodesClaimingAtOnceThroughTheLogGetOneWinner(t *testing.T) {
	m := newMember(t, "n1", "127.0.0.1:18934", true)
	require.NoError(t, m.node.WaitLeader(5*time.Second))
	run := func(owner string) error {
		return m.node.Apply(Command{Type: CmdClaimSetting, Key: "k", Value: ClaimValue(owner, time.Now().Add(time.Minute)), Now: time.Now().UTC()}, 5*time.Second)
	}
	errs := make(chan error, 2)
	go func() { errs <- run("a") }()
	go func() { errs <- run("b") }()
	e1, e2 := <-errs, <-errs
	assert.True(t, (e1 == nil) != (e2 == nil), "exactly one claim wins: %v / %v", e1, e2)
}
