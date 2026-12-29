package replicated

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var nonce atomic.Int64

func nextNonce() string { return strconv.FormatInt(nonce.Add(1), 10) }

func claim(n *Node, key, owner string, ttl time.Duration) error {
	return n.Apply(Command{Type: CmdClaimSetting, Key: key, Value: ClaimValue(owner, ttl, nextNonce())}, 5*time.Second)
}

func leaderNode(t *testing.T, addr string) *Node {
	t.Helper()
	m := newMember(t, "n1", addr, true)
	require.NoError(t, m.node.WaitLeader(5*time.Second))
	return m.node
}

func TestAClaimIsHeldWhileItsOwnerRenewsItAndGivenUpWhenItStops(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18930")
	// A renewal that is late by more than the lease would let b in, so the lease is long next to what a busy runner can
	// delay a write by; waiting longer than the lease is the safe direction.
	ttl := time.Second

	require.NoError(t, claim(n, "k", "a", ttl))
	assert.ErrorIs(t, claim(n, "k", "b", ttl), ErrClaimed, "b waits while a holds it")

	for i := 0; i < 4; i++ { // a keeps renewing for longer than one lease
		time.Sleep(300 * time.Millisecond)
		require.NoError(t, claim(n, "k", "a", ttl), "a renews")
		assert.ErrorIs(t, claim(n, "k", "b", ttl), ErrClaimed, "the renewals keep b out")
	}

	time.Sleep(ttl + 100*time.Millisecond) // a stops
	require.NoError(t, claim(n, "k", "b", ttl), "a lease nobody renewed can be taken")
	assert.ErrorIs(t, claim(n, "k", "a", ttl), ErrClaimed)
}

func TestAClaimGivenUpIsFreeAtOnce(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18932")
	require.NoError(t, claim(n, "k", "a", time.Minute))
	require.NoError(t, claim(n, "k", "a", 0))
	require.NoError(t, claim(n, "k", "b", time.Minute))
}

// The caller's clock plays no part: a command stamped hours off neither steals
// a live lease nor loses its own.
func TestAClaimIgnoresTheCallersClock(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18934")
	for _, skew := range []time.Duration{-6 * time.Hour, 6 * time.Hour} {
		key := "k" + skew.String()
		with := func(owner string) error {
			return n.Apply(Command{Type: CmdClaimSetting, Key: key, Value: ClaimValue(owner, time.Minute, nextNonce()), Now: time.Now().Add(skew)}, 5*time.Second)
		}
		require.NoError(t, with("a"))
		assert.ErrorIs(t, with("b"), ErrClaimed, "a clock %s off does not steal a live lease", skew)
		require.NoError(t, with("a"), "and the holder keeps its own")
	}
}

// A leader that has not seen the current value change for a whole lease counts
// from when it first saw it, so a new leader never steals early.
func TestANewLeaderWaitsAFullLeaseBeforeItBelievesOneRanOut(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18936")
	require.NoError(t, claim(n, "k", "a", 400*time.Millisecond))
	n.fsm.claims = claimBook{} // as on a node that has just become leader
	assert.ErrorIs(t, claim(n, "k", "b", 400*time.Millisecond), ErrClaimed)
	time.Sleep(450 * time.Millisecond)
	require.NoError(t, claim(n, "k", "b", 400*time.Millisecond))
}

func TestAClaimNeedsAnOwnerATtlAndANonce(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18938")
	assert.Error(t, n.Apply(Command{Type: CmdClaimSetting, Key: "k", Value: "nobody"}, 5*time.Second))
	assert.Error(t, n.Apply(Command{Type: CmdClaimSetting, Value: ClaimValue("a", time.Second, "1")}, 5*time.Second))
}

// Of two nodes claiming the same key through the log, one wins.
func TestTwoNodesClaimingAtOnceThroughTheLogGetOneWinner(t *testing.T) {
	n := leaderNode(t, "127.0.0.1:18940")
	errs := make(chan error, 2)
	go func() { errs <- claim(n, "k", "a", time.Minute) }()
	go func() { errs <- claim(n, "k", "b", time.Minute) }()
	e1, e2 := <-errs, <-errs
	assert.True(t, (e1 == nil) != (e2 == nil), "exactly one claim wins: %v / %v", e1, e2)
}

// The store alone refuses to replace a claim it was not told about.
func TestTheStoreOnlyReplacesTheClaimTheLeaderSaw(t *testing.T) {
	m := newMember(t, "n1", "127.0.0.1:18942", true)
	put := func(v string, expect *string) error {
		return m.store.Apply(Command{Type: CmdClaimSetting, Key: "k", Value: v, Expect: expect})
	}
	first := ClaimValue("a", time.Minute, "1")
	require.NoError(t, put(first, nil))
	assert.ErrorIs(t, put(ClaimValue("b", time.Minute, "2"), nil), ErrClaimed, "someone claimed it since the leader looked")
	stale := "someone|1|0"
	assert.ErrorIs(t, put(ClaimValue("b", time.Minute, "2"), &stale), ErrClaimed)
	require.NoError(t, put(ClaimValue("b", time.Minute, "2"), &first))
}
