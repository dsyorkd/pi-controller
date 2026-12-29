package services

import (
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// holderNode is one fleet node's CA service. All of them share one database here,
// which stands in for the shared settings every node holds.
func holderNode(t *testing.T, db *storage.Database, repl Replicator, id string, first, candidate bool) *CAService {
	t.Helper()
	dir := t.TempDir()
	svc := NewCAService(db, dir)
	svc.SetReplicator(repl)
	svc.SetJoiner(!first)
	svc.SetSealingSecret([]byte("a-fleet-secret-of-some-length-0123"))
	require.NoError(t, svc.EnableHolderKeys(id, filepath.Join(dir, "holder"), candidate))
	return svc
}

func TestOnlyAHolderCanOpenTheRootAndAHolderCanMakeAnother(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	c := holderNode(t, f.db, repl, "pi-c", false, false)

	root, err := a.Init("test fleet")
	require.NoError(t, err, "the first node makes the root and holds it")
	assert.Equal(t, []string{"pi-a"}, a.Holders())
	assert.True(t, a.IsHolder())

	// Nobody else has it, and the fleet secret does not open anything.
	_, err = b.Get()
	assert.ErrorIs(t, err, ErrNotHolder)
	assert.Contains(t, err.Error(), "holders: pi-a", "a page served by a node that cannot sign can say where to go")
	_, err = c.Get()
	assert.ErrorIs(t, err, ErrNotHolder)
	pub, err := c.PublicRoot()
	require.NoError(t, err, "a node that cannot sign still shows the public root")
	assert.Equal(t, root.Fingerprint(), pub.Fingerprint())
	assert.False(t, b.IsHolder())
	_, legacy := settingValue(t, f.db, caRootSetting)
	assert.False(t, legacy, "no copy sealed with the fleet secret")

	// Everyone can read the public root certificate.
	pem, ok := c.SharedRootCertPEM()
	require.True(t, ok)
	assert.Equal(t, string(root.CACertPEM()), string(pem))

	// A holder makes another node a holder.
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)
	assert.ErrorIs(t, a.AddHolder("tester", "pi-b", ""), ErrInvalidInput, "the fingerprint has to be confirmed")
	assert.ErrorIs(t, a.AddHolder("tester", "pi-b", "00:11"), ErrInvalidInput)
	shown, err := a.HolderKeyFingerprint("pi-b")
	require.NoError(t, err)
	assert.Equal(t, fp, shown, "what the fleet has for pi-b is what pi-b shows")
	require.NoError(t, a.AddHolder("tester", "pi-b", fp))
	got, err := b.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())
	assert.Equal(t, []string{"pi-a", "pi-b"}, a.Holders())
	_, err = c.Get()
	assert.ErrorIs(t, err, ErrNotHolder, "pi-c was never given a copy")

	// A node that is not a holder cannot make one, and cannot add a node that never published a key.
	assert.ErrorIs(t, c.AddHolder("tester", "pi-b", fp), ErrNotHolder)
	assert.ErrorIs(t, a.AddHolder("tester", "pi-unknown", fp), ErrNotFound)
}

func TestTheLastHolderCannotBeRemoved(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)

	assert.ErrorIs(t, a.RemoveHolder("tester", "pi-a"), ErrConflict, "the only holder")
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)
	require.NoError(t, a.AddHolder("tester", "pi-b", fp))
	require.NoError(t, a.RemoveHolder("tester", "pi-a"))
	assert.Equal(t, []string{"pi-b"}, b.Holders())
	_, err = b.Get()
	require.NoError(t, err)
}

// A node that already holds a different root than the fleet's is refused.
func TestAHolderWithARootOfItsOwnIsRefused(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)

	other := holderNode(t, f.db, repl, "pi-x", true, true)
	_, err = other.Init("another fleet") // thinks it founds a fleet, but one exists
	assert.ErrorIs(t, err, ErrNotHolder)
}

// A fleet that began with the fleet secret moves to holder keys on its first node.
func TestAFleetSecretSealedRootMovesToTheFirstNodesKey(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	dir := t.TempDir()
	old := NewCAService(f.db, dir)
	old.SetReplicator(repl)
	old.SetSealingSecret([]byte("a-fleet-secret-of-some-length-0123"))
	root, err := old.Init("old fleet")
	require.NoError(t, err)
	_, legacy := settingValue(t, f.db, caRootSetting)
	require.True(t, legacy)

	moved := NewCAService(f.db, dir) // same node, same data directory
	moved.SetReplicator(repl)
	moved.SetSealingSecret([]byte("a-fleet-secret-of-some-length-0123"))
	require.NoError(t, moved.EnableHolderKeys("pi-a", filepath.Join(dir, "holder"), true))
	got, err := moved.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())
	assert.Equal(t, []string{"pi-a"}, moved.Holders())
	_, legacy = settingValue(t, f.db, caRootSetting)
	assert.False(t, legacy, "the copy the fleet secret opens is gone")
}

// A write forwarded by a member that is not a holder cannot change who holds the
// root, whichever command carries it.
func TestAMemberThatIsNotAHolderCannotChangeTheHolderRecords(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	_ = holderNode(t, f.db, repl, "pi-b", false, true)
	_ = holderNode(t, f.db, repl, "pi-c", false, false)
	_, err := a.Init("test fleet")
	require.NoError(t, err)

	types := []string{replicated.CmdSetSetting, replicated.CmdDeleteSetting, replicated.CmdConsumeSetting, replicated.CmdClaimSetting}
	for _, typ := range types {
		for _, key := range []string{caHolderPrefix + "pi-a", caHolderPrefix + "pi-b", caCertSetting, caRootNodePrefix + "pi-a", caRootNodePrefix + "pi-c", caRootSetting,
			nodeKeyPrefix + "pi-a", nodeKeyPrefix + "pi-b"} {
			err := a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: key})
			assert.ErrorIs(t, err, ErrUnauthorized, "%s on %s by a member that is not a holder", typ, key)
		}
		// Its own public key it may publish; other settings are not guarded.
		assert.NoError(t, a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: caHolderPrefix + "pi-c"}))
		assert.NoError(t, a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: nodeKeyPrefix + "pi-c"}), "a member may pin its own key")
		assert.NoError(t, a.GuardWrite("pi-a", replicated.Command{Type: typ, Key: nodeKeyPrefix + "pi-c"}), "a holder may pin any node")
		assert.NoError(t, a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: "node.cleanup.aa"}))
		// A holder may change any of them.
		assert.NoError(t, a.GuardWrite("pi-a", replicated.Command{Type: typ, Key: caHolderPrefix + "pi-c"}))
		assert.NoError(t, a.GuardWrite("pi-a", replicated.Command{Type: typ, Key: caRootNodePrefix + "pi-c"}))
	}
	assert.NoError(t, a.GuardWrite("pi-c", replicated.Command{Type: replicated.CmdUserUpsert}), "other commands are not the guard's business")
}

// A node with holder keys off must not make a root of its own, or write the old
// sealed copy back, in a fleet that keeps its root on holders.
func TestANodeWithHolderKeysOffStopsInAHolderFleet(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	root, err := a.Init("test fleet")
	require.NoError(t, err)
	before, _ := settingValue(t, f.db, caCertSetting)

	dir := t.TempDir()
	old := NewCAService(f.db, dir)
	old.SetReplicator(repl)
	old.SetSealingSecret([]byte("a-fleet-secret-of-some-length-0123"))
	_, err = old.Init("an older build would make this root")
	assert.ErrorIs(t, err, ErrHolderFleet)
	assert.False(t, ca.Exists(dir), "no root was made")
	_, legacy := settingValue(t, f.db, caRootSetting)
	assert.False(t, legacy, "and no sealed copy was written back")
	after, _ := settingValue(t, f.db, caCertSetting)
	assert.Equal(t, before, after, "the fleet's certificate is untouched")
	assert.Equal(t, string(root.CACertPEM()), after)
}

// Two removals at once, from two nodes, cannot leave the fleet with no holder.
func TestTwoRemovalsAtOnceCannotLeaveNoHolder(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)
	require.NoError(t, a.AddHolder("tester", "pi-b", fp))
	require.Equal(t, []string{"pi-a", "pi-b"}, a.Holders())

	for round := 0; round < 5; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; errs[0] = a.RemoveHolder("one", "pi-a") }()
		go func() { defer wg.Done(); <-start; errs[1] = b.RemoveHolder("two", "pi-b") }()
		close(start)
		wg.Wait()
		assert.NotEmpty(t, a.Holders(), "round %d: a holder is left", round)
		assert.False(t, errs[0] == nil && errs[1] == nil, "round %d: not both removals went through", round)
		for _, e := range errs {
			if e != nil {
				assert.ErrorIs(t, e, ErrConflict, "round %d: the refused one says why", round)
			}
		}
		// Put the removed one back for the next round.
		for _, id := range []string{"pi-a", "pi-b"} {
			if len(a.Holders()) == 2 {
				break
			}
			node := map[string]*CAService{"pi-a": a, "pi-b": b}[id]
			fp, ferr := node.LocalHolderFingerprint()
			require.NoError(t, ferr)
			survivor := a
			if len(a.Holders()) == 1 && a.Holders()[0] == "pi-b" {
				survivor = b
			}
			require.NoError(t, survivor.AddHolder("tester", id, fp))
		}
	}
}

// With holder keys off, changing holders is a conflict that says so, and nothing changes.
func TestChangingHoldersWithTheSettingOffChangesNothing(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	off := NewCAService(f.db, t.TempDir())
	off.SetReplicator(repl)
	var before int64
	require.NoError(t, f.db.DB().Model(&models.Setting{}).Count(&before).Error)

	err := off.AddHolder("tester", "pi-b", "AA:BB")
	assert.ErrorIs(t, err, ErrHolderKeysOff)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "holder keys are off")
	assert.ErrorIs(t, off.RemoveHolder("tester", "pi-b"), ErrHolderKeysOff)
	var after int64
	require.NoError(t, f.db.DB().Model(&models.Setting{}).Count(&after).Error)
	assert.Equal(t, before, after, "not even an audit record was written")
}

func TestRemovingANodeThatIsNotAHolderSaysNotFound(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	_ = holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	assert.ErrorIs(t, a.RemoveHolder("tester", "pi-zzz"), ErrNotFound)
	assert.ErrorIs(t, a.RemoveHolder("tester", "pi-b"), ErrNotFound, "it published a key but was never made a holder")
	assert.Equal(t, []string{"pi-a"}, a.Holders())
}

// A change of holders is recorded before it is made and settled after, with who
// asked and the key's fingerprint, and never the key.
func TestChangesOfHoldersAreRecordedBeforeAndAfter(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)

	require.NoError(t, a.AddHolder("spencer", "pi-b", fp))
	require.NoError(t, a.RemoveHolder("spencer", "pi-a"))
	require.Error(t, b.RemoveHolder("spencer", "pi-b"), "the last holder cannot be removed")

	log := a.CAAudit(20)
	require.Len(t, log, 3, "one record per change, settled in place")
	byAction := map[string][]CAAuditEntry{}
	for _, e := range log {
		byAction[e.Action] = append(byAction[e.Action], e)
		assert.Equal(t, "spencer", e.Actor)
		assert.NotEmpty(t, e.Fingerprint)
		assert.NotContains(t, e.Detail+e.Fingerprint, "BEGIN")
	}
	require.Len(t, byAction["holder.add"], 1)
	assert.Equal(t, "ok", byAction["holder.add"][0].Result)
	assert.Equal(t, fp, byAction["holder.add"][0].Fingerprint)
	var failed int
	for _, e := range byAction["holder.remove"] {
		if e.Result == "failed" {
			failed++
		}
	}
	assert.Equal(t, 1, failed, "the refused removal is recorded as failed")
}

// A fleet that starts together has no leader for a moment. Publishing this
// node's holder key must not stop the node: it is tried again, and a key that is
// already recorded needs no write at all.
func TestHolderKeyPublishWaitsForALeader(t *testing.T) {
	f := newLifeFixture(t)
	dir := t.TempDir()
	noLeader := &toggleReplicator{err: replicated.ErrNotLeader{}}

	svc := NewCAService(f.db, dir)
	svc.SetReplicator(noLeader)
	notes := &noteLog{}
	svc.SetNotify(notes.add)
	t.Cleanup(svc.Close)
	old := holderPublishRetry
	holderPublishRetry = 10 * time.Millisecond
	t.Cleanup(func() { holderPublishRetry = old })

	require.NoError(t, svc.EnableHolderKeys("pi-a", filepath.Join(dir, "holder"), true), "no leader is not a start-up failure")
	_, published := settingValue(t, f.db, caHolderPrefix+"pi-a")
	assert.False(t, published)
	assert.True(t, notes.has("warn:"), "a deferred publish is said out loud")

	noLeader.allow(f.db)
	require.Eventually(t, func() bool {
		_, ok := settingValue(t, f.db, caHolderPrefix+"pi-a")
		return ok
	}, 5*time.Second, 20*time.Millisecond, "the key is published once there is a leader")
	require.Eventually(t, func() bool { return notes.has("info:") }, 5*time.Second, 20*time.Millisecond)

	// Closing the service ends a retry that is still waiting.
	stopped := NewCAService(f.db, t.TempDir())
	blocked := &toggleReplicator{err: replicated.ErrNotLeader{}}
	stopped.SetReplicator(blocked)
	require.NoError(t, stopped.EnableHolderKeys("pi-q", filepath.Join(t.TempDir(), "holder"), true))
	stopped.Close()
	blocked.allow(f.db)
	time.Sleep(100 * time.Millisecond)
	_, late := settingValue(t, f.db, caHolderPrefix+"pi-q")
	assert.False(t, late, "a stopped retry writes nothing")

	// Restarted with the key already recorded: no write, so no leader needed.
	again := NewCAService(f.db, dir)
	again.SetReplicator(&toggleReplicator{err: errors.New("must not write")})
	require.NoError(t, again.EnableHolderKeys("pi-a", filepath.Join(dir, "holder"), true))

	// Any other failure is still a failure.
	other := NewCAService(f.db, t.TempDir())
	other.SetReplicator(&toggleReplicator{err: errors.New("disk full")})
	assert.Error(t, other.EnableHolderKeys("pi-z", filepath.Join(t.TempDir(), "holder"), true))
}

// toggleReplicator fails every write until allow is called, then applies them to
// the database like the single-node replicator does.
type toggleReplicator struct {
	mu  sync.Mutex
	err error
	db  *storage.Database
}

func (r *toggleReplicator) allow(db *storage.Database) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err, r.db = nil, db
}

func (r *toggleReplicator) Replicate(cmd replicated.Command) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	return putSetting(r.db.DB(), nil, cmd.Key, cmd.Value)
}
