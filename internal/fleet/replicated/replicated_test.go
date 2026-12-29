package replicated

import (
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

type member struct {
	id    string
	addr  string
	dir   string
	db    *storage.Database
	node  *Node
	store MultiStore
	// peers is the group this member was built in by threeNodes, so a write can go to whichever of them leads.
	peers []*member
}

func newMember(t *testing.T, id, addr string, bootstrap bool) *member {
	t.Helper()
	return newMemberCfg(t, id, addr, bootstrap, nil)
}

// newMemberCfg is newMember with a chance to change the node's configuration first.
func newMemberCfg(t *testing.T, id, addr string, bootstrap bool, tune func(*Config)) *member {
	t.Helper()
	cfg := storage.DefaultConfig()
	dir := t.TempDir()
	cfg.Path = filepath.Join(dir, "pi.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	store := NewMultiStore(db.DB())
	c := Config{ID: id, Addr: addr, DataDir: filepath.Join(dir, "raft"), Store: store, Bootstrap: bootstrap, Fast: true, PlaintextForTests: true}
	if tune != nil {
		tune(&c)
	}
	n, err := Start(c)
	require.NoError(t, err)
	m := &member{id: id, addr: addr, dir: dir, db: db, node: n, store: store}
	t.Cleanup(func() { _ = m.node.Close() })
	return m
}

func (m *member) setting(key string) (string, bool) {
	var s models.Setting
	if err := m.db.DB().First(&s, "key = ?", key).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	} else if err != nil {
		return "", false
	}
	return s.Value, true
}

func waitLeader(t *testing.T, ms ...*member) *member {
	t.Helper()
	var leader *member
	require.Eventually(t, func() bool {
		leader = nil
		for _, m := range ms {
			if m.node.IsLeader() {
				leader = m
			}
		}
		return leader != nil
	}, 10*time.Second, 50*time.Millisecond)
	return leader
}

func threeNodes(t *testing.T, base int) (a, b, c *member) {
	t.Helper()
	a = newMember(t, "pi-03", addr(base), true)
	waitLeader(t, a)
	b = newMember(t, "pi-04", addr(base+1), false)
	c = newMember(t, "pi-05", addr(base+2), false)
	all := []*member{a, b, c}
	addVoter(t, all, b)
	// With two voters the leader needs the second one to answer before its lease runs out. A node still
	// catching up on a slow disk can make it step down, so the third is added once the second has caught up
	// (the controller does the same: it adds a node without a vote first, see AddVoter).
	require.Eventually(t, func() bool {
		for _, m := range all {
			if m.node.IsLeader() {
				return b.node.r.AppliedIndex() >= m.node.r.LastIndex()
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond, "the second node catches up")
	addVoter(t, all, c)
	for _, m := range all {
		m.peers = all
	}
	// Return only once the group has settled. The test's election timeouts are a few tens of milliseconds, so on a
	// busy runner a follower can miss a heartbeat and win an election right after the last voter joins; a test that
	// then writes to `a` would be told the leader changed.
	waitStableLeader(t, all)
	return
}

// waitStableLeader waits until one member leads, every member names it as the leader, and that has held for a
// full second of checks.
func waitStableLeader(t *testing.T, members []*member) *member {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var leader *member
	held := 0
	for time.Now().Before(deadline) {
		var now *member
		leaders := 0
		for _, m := range members {
			if m.node.IsLeader() {
				now = m
				leaders++
			}
		}
		agreed := leaders == 1
		if agreed {
			for _, m := range members {
				if m.node.Leader() != now.addr {
					agreed = false
				}
			}
		}
		switch {
		case !agreed:
			held, leader = 0, nil
		case now == leader:
			held++
		default:
			held, leader = 1, now
		}
		if held >= 10 {
			return leader
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the group did not settle on one leader in 30s")
	return nil
}

// addVoter makes m a voter through whichever of the members leads. With two voters a leader can step down when the new
// one is slow to answer on a busy machine, and the group then has no leader for a moment: the write is tried again on
// the next one that leads (adding a voter that is already one changes nothing).
func addVoter(t *testing.T, members []*member, m *member) {
	t.Helper()
	onLeader(t, members, func(n *Node) error { return n.AddVoter(m.id, m.addr) })
}

// addVoters adds each joiner in turn, through whichever member leads.
func addVoters(t *testing.T, members []*member, joiners ...*member) {
	t.Helper()
	for _, m := range joiners {
		addVoter(t, members, m)
	}
}

func addr(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

// freeAddr is an address nothing is listening on right now, for tests that must not depend on a fixed port being free.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	a := l.Addr().String()
	require.NoError(t, l.Close())
	return a
}

func TestAWriteOnTheLeaderReachesEveryNode(t *testing.T) {
	a, b, c := threeNodes(t, 18100)

	mustApply(t, a, Command{Type: CmdSetSetting, Key: "netdata_url", Value: "http://10.0.0.5:19999"})

	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool { v, ok := m.setting("netdata_url"); return ok && v == "http://10.0.0.5:19999" }, settle, 50*time.Millisecond, m.id)
	}

	// An update replaces the value everywhere.
	mustApply(t, a, Command{Type: CmdSetSetting, Key: "netdata_url", Value: "http://10.0.0.6:19999"})
	require.Eventually(t, func() bool { v, _ := c.setting("netdata_url"); return v == "http://10.0.0.6:19999" }, settle, 50*time.Millisecond)
}

func TestAFollowerRefusesWritesAndNamesTheLeader(t *testing.T) {
	a, b, _ := threeNodes(t, 18110)
	// b learns who leads from the first heartbeat, which can arrive after
	// the join returns; wait for it so the error can name the leader.
	require.Eventually(t, func() bool { return b.node.Leader() == a.addr }, settle, 20*time.Millisecond)
	err := b.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, time.Second)
	var nl ErrNotLeader
	require.ErrorAs(t, err, &nl)
	assert.Equal(t, a.addr, nl.Leader)
}

func TestTheFleetKeepsWorkingAfterTheLeaderDies(t *testing.T) {
	a, b, c := threeNodes(t, 18120)
	mustApply(t, a, Command{Type: CmdSetSetting, Key: "before", Value: "1"})
	require.Eventually(t, func() bool { _, ok := c.setting("before"); return ok }, settle, 50*time.Millisecond)

	require.NoError(t, a.node.Close())

	leader := waitLeader(t, b, c)
	mustApply(t, leader, Command{Type: CmdSetSetting, Key: "after", Value: "2"})
	other := b
	if leader == b {
		other = c
	}
	require.Eventually(t, func() bool { v, ok := other.setting("after"); return ok && v == "2" }, settle, 50*time.Millisecond)
	v, _ := other.setting("before")
	assert.Equal(t, "1", v, "records written before the failure survive it")
}

func TestWithoutAMajorityWritesFailInsteadOfHanging(t *testing.T) {
	a, b, c := threeNodes(t, 18130)
	require.NoError(t, b.node.Close())
	require.NoError(t, c.node.Close())

	start := time.Now()
	err := a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 2*time.Second)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 8*time.Second)
}

func TestARestartedNodeKeepsItsState(t *testing.T) {
	a := newMember(t, "pi-03", addr(18140), true)
	waitLeader(t, a)
	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second))
	require.NoError(t, a.node.Close())

	// Same data dir and database, started again without bootstrapping.
	n, err := Start(Config{ID: a.id, Addr: a.addr, DataDir: filepath.Join(a.dir, "raft"), Store: a.store, Fast: true, PlaintextForTests: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	a.node = n
	waitLeader(t, a)
	v, ok := a.setting("k")
	assert.True(t, ok)
	assert.Equal(t, "v", v)
}

func TestSnapshotRoundTrip(t *testing.T) {
	a := newMember(t, "pi-03", addr(18150), true)
	require.NoError(t, a.store.Apply(Command{Type: CmdSetSetting, Key: "x", Value: "1"}))
	require.NoError(t, a.store.Apply(Command{Type: CmdSetSetting, Key: "y", Value: "2"}))
	snap, err := a.store.Snapshot()
	require.NoError(t, err)

	b := newMember(t, "pi-04", addr(18151), true)
	require.NoError(t, b.store.Apply(Command{Type: CmdSetSetting, Key: "stale", Value: "old"}))
	require.NoError(t, b.store.Restore(snap))
	_, stale := b.setting("stale")
	assert.False(t, stale, "restore replaces what was there")
	v, _ := b.setting("y")
	assert.Equal(t, "2", v)
}

func TestInvalidConfigAndUnknownCommand(t *testing.T) {
	_, err := Start(Config{})
	assert.Error(t, err)
	a := newMember(t, "pi-03", addr(18160), true)
	waitLeader(t, a)
	assert.Error(t, a.node.Apply(Command{Type: "nope"}, 2*time.Second))
}

func TestAGroupWithoutTLSIsRefusedUnlessATestAsksForIt(t *testing.T) {
	dir := t.TempDir()
	_, err := Start(Config{ID: "a", Addr: "127.0.0.1:0", DataDir: filepath.Join(dir, "raft"), Store: NewMultiStore(nil), Bootstrap: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TLS is required")
}

// stepLeaderDown moves leadership away from the current leader on purpose and returns that member. Raft's transfer is
// a request that gives up when the chosen follower does not catch up in an election timeout, which a slow runner does
// not always manage, so a refused or timed out transfer is asked again (of whoever leads by then) a few times.
func stepLeaderDown(t *testing.T, all []*member) *member {
	t.Helper()
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		leader := waitStableLeader(t, all)
		if err = leader.node.r.LeadershipTransfer().Error(); err != nil {
			t.Logf("leadership transfer from %s, attempt %d: %v", leader.id, attempt+1, err)
			time.Sleep(500 * time.Millisecond) // let a lagging follower catch up
			continue
		}
		require.Eventually(t, func() bool { return !leader.node.IsLeader() }, settle, 20*time.Millisecond)
		return leader
	}
	require.NoError(t, err, "leadership could not be moved in five attempts")
	return nil
}

// settle is how long a test waits for something that normally takes milliseconds: the packages run under -race on a
// busy runner, and a wait that succeeds early costs nothing.
const settle = 20 * time.Second

// A write made right after the leader steps down still lands, once. Leadership is moved on purpose here, the thing a
// busy machine does by accident, and the write goes through the helper that follows the leader.
func TestAWriteFollowsTheLeaderWhenItStepsDown(t *testing.T) {
	a, b, c := threeNodes(t, 18170)
	all := []*member{a, b, c}
	first := stepLeaderDown(t, all)

	mustApply(t, first, Command{Type: CmdNodeUpsert, Node: pi("pi-09", "aa:00:00:00:00:09", "10.0.0.9")})
	waitStableLeader(t, all)
	for _, m := range all {
		m := m
		require.Eventually(t, func() bool { _, ok := m.nodeByMAC("aa:00:00:00:00:09"); return ok }, settle, 50*time.Millisecond, m.id)
		var count int64
		m.db.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:09").Count(&count)
		assert.EqualValues(t, 1, count, "%s holds the node once", m.id)
	}
}

// holdStore delays every Apply until released, to keep a command in flight.
type holdStore struct {
	Store
	entered chan struct{}
	release chan struct{}
}

func (h *holdStore) Apply(cmd Command) error {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.release
	return h.Store.Apply(cmd)
}

// A node that is closed while a command is in flight stops waiting for it and says it cannot tell what became of
// it, instead of waiting for an answer raft may never give.
func TestACommandInFlightWhenTheNodeClosesIsNotWaitedOnForever(t *testing.T) {
	var hold *holdStore
	a := newMemberCfg(t, "pi-03", addr(18180), true, func(c *Config) {
		hold = &holdStore{Store: c.Store, entered: make(chan struct{}, 1), release: make(chan struct{})}
		c.Store = hold
	})
	waitLeader(t, a)

	result := make(chan error, 1)
	go func() {
		result <- a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second)
	}()
	select {
	case <-hold.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the command never reached the store")
	}

	closed := make(chan struct{})
	go func() { _ = a.node.Close(); close(closed) }()
	select {
	case err := <-result:
		assert.ErrorIs(t, err, ErrOutcomeUnknown)
	case <-time.After(5 * time.Second):
		t.Fatal("the call kept waiting after its node was closed")
	}
	close(hold.release) // let the node finish shutting down
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the node did not finish closing")
	}
}
