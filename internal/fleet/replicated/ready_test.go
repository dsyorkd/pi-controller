package replicated

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func TestNoReplicationIsAlwaysCaughtUp(t *testing.T) {
	var n *Node
	assert.True(t, n.CaughtUp())
}

// A one-node group (what `pi fleet recover` leaves) becomes caught up by itself.
func TestAOneNodeGroupBecomesCaughtUp(t *testing.T) {
	m := newMember(t, "solo", "127.0.0.1:18830", true)
	waitLeader(t, m)
	require.Eventually(t, m.node.CaughtUp, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, m.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second))
	assert.True(t, m.node.CaughtUp())
}

func TestANodeThatHasNotBeenCheckedIsNotCaughtUp(t *testing.T) {
	n := &Node{}
	assert.False(t, n.CaughtUp(), "the starting state is not ready")
	n.ready.ok.Store(true)
	n.ready.at.Store(time.Now().Add(-2 * readyStale).UnixNano())
	assert.False(t, n.CaughtUp(), "and a check that has gone stale does not count")
	n.ready.at.Store(time.Now().UnixNano())
	assert.True(t, n.CaughtUp())
}

// A session is ended while a follower is down. After the follower restarts it
// must not report itself caught up before that change is in its own store.
func TestARestartedFollowerIsNotCaughtUpUntilItHasWhatItMissed(t *testing.T) {
	t.Run("catching up from the log", func(t *testing.T) { restartedFollower(t, 0, 18920) })
	// The leader has dropped the entries it missed, so it must install a snapshot.
	t.Run("catching up from a snapshot", func(t *testing.T) { restartedFollower(t, 20, 18960) })
}

// onLeader runs do on whichever of the members is the leader, again on the next
// leader if leadership moves meanwhile. The test's Raft timeouts are a few tens
// of milliseconds (Fast), so on a busy machine a leader can lose its lease and
// the group elects another; that is Raft working, and what these tests check
// does not depend on which node leads. Only idempotent commands go through it,
// since a retry after "outcome unknown" may run the command twice.
func onLeader(t *testing.T, members []*member, do func(*Node) error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		for _, m := range members {
			if !m.node.IsLeader() {
				continue
			}
			if err = do(m.node); err == nil {
				return
			}
			if !leaderChanged(err) {
				require.NoError(t, err) // a real failure, not a leader change
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, err, "no leader accepted the change in 30s")
	t.Fatal("no leader was elected in 30s")
}

// leaderChanged says whether err only means leadership moved while the command was being sent.
func leaderChanged(err error) bool {
	var nl ErrNotLeader
	return errors.As(err, &nl) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, raft.ErrNotLeader) ||
		errors.Is(err, raft.ErrLeadershipLost) || strings.Contains(err.Error(), "not the leader")
}

func restartedFollower(t *testing.T, compactEvery, base int) {
	t.Helper()
	old := readyEvery
	readyEvery = 20 * time.Millisecond
	t.Cleanup(func() { readyEvery = old })

	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()

	tcA := nodeTLS(t, fleetCA, root, "pi-03")
	compact := func(c *Config) { c.CompactEvery = compactEvery }
	a := newTLSMember(t, "pi-03", addr(base), true, tcA, compact)
	serveForward(t, a, tcA)
	waitLeader(t, a)
	tcB := nodeTLS(t, fleetCA, root, "pi-04")
	b := newTLSMember(t, "pi-04", addr(base+10), false, tcB, compact)
	serveForward(t, b, tcB)
	tcC := nodeTLS(t, fleetCA, root, "pi-05")
	c := newTLSMember(t, "pi-05", addr(base+30), false, tcC, compact)
	serveForward(t, c, tcC)
	addVoters(t, []*member{a, b, c}, b, c)
	require.Eventually(t, func() bool { return a.node.CaughtUp() && b.node.CaughtUp() && c.node.CaughtUp() }, 10*time.Second, 20*time.Millisecond)

	// one follower goes down (the other two still have a majority); the leader
	// ends a session meanwhile
	require.NoError(t, b.node.Close())
	// Many entries, so the follower has to catch up in several steps, and for a
	// while it has applied everything it has been sent yet is far behind.
	live := []*member{a, c} // b is down
	for i := 0; i < 120; i++ {
		onLeader(t, live, func(n *Node) error {
			return n.Apply(Command{Type: CmdSetSetting, Key: "filler-" + strconv.Itoa(i), Value: "x"}, 10*time.Second)
		})
	}
	onLeader(t, live, func(n *Node) error {
		return n.Apply(Command{Type: CmdSetSetting, Key: "session-ended", Value: "yes"}, 10*time.Second)
	})

	n, err := Start(Config{ID: b.id, Addr: b.addr, DataDir: filepath.Join(b.dir, "raft"), Store: b.store, Fast: true, CompactEvery: compactEvery, TLS: tcB})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	b.node = n
	fwd, err := ForwardAddr(b.addr)
	require.NoError(t, err)
	stop, err := n.ServeForward(fwd, tcB)
	require.NoError(t, err)
	t.Cleanup(stop)

	// Whenever it says it is caught up, the change must already be in its store.
	deadline := time.Now().Add(15 * time.Second)
	for !n.CaughtUp() {
		require.True(t, time.Now().Before(deadline), "the follower never became caught up")
		time.Sleep(time.Millisecond)
	}
	if compactEvery > 0 {
		assert.NotEqual(t, "0", n.r.Stats()["last_snapshot_index"], "the follower really did install a snapshot")
	}
	v, ok := b.setting("session-ended")
	require.True(t, ok, "caught up, so the change that was missed is in its own store")
	assert.Equal(t, "yes", v)
}

func TestAFollowerThatCannotAskTheLeaderIsNotCaughtUp(t *testing.T) {
	a, b, _ := threeNodes(t, 18940) // no forwarding port in this group
	waitLeader(t, a)
	require.Eventually(t, func() bool { return b.node.Leader() == a.addr }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(3 * readyEvery)
	assert.True(t, a.node.CaughtUp(), "the leader needs no one to ask")
	assert.False(t, b.node.CaughtUp(), "a follower that cannot ask is held back")
}

func TestRaftWarningsReachTheLogger(t *testing.T) {
	var got []string
	l := warnLogger(func(m string) { got = append(got, m) })
	l.Info("quiet")
	l.Debug("quieter")
	l.Warn("failed to accept connection", "error", "tls: bad certificate")
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "bad certificate")
}
