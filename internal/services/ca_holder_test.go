package services

import (
	"path/filepath"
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
	_, err = c.Get()
	assert.ErrorIs(t, err, ErrNotHolder)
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
	assert.ErrorIs(t, a.AddHolder("pi-b", ""), ErrInvalidInput, "the fingerprint has to be confirmed")
	assert.ErrorIs(t, a.AddHolder("pi-b", "00:11"), ErrInvalidInput)
	shown, err := a.HolderKeyFingerprint("pi-b")
	require.NoError(t, err)
	assert.Equal(t, fp, shown, "what the fleet has for pi-b is what pi-b shows")
	require.NoError(t, a.AddHolder("pi-b", fp))
	got, err := b.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())
	assert.Equal(t, []string{"pi-a", "pi-b"}, a.Holders())
	_, err = c.Get()
	assert.ErrorIs(t, err, ErrNotHolder, "pi-c was never given a copy")

	// A node that is not a holder cannot make one, and cannot add a node that never published a key.
	assert.ErrorIs(t, c.AddHolder("pi-b", fp), ErrNotHolder)
	assert.ErrorIs(t, a.AddHolder("pi-unknown", fp), ErrNotFound)
}

func TestTheLastHolderCannotBeRemoved(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)

	assert.ErrorIs(t, a.RemoveHolder("pi-a"), ErrConflict, "the only holder")
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)
	require.NoError(t, a.AddHolder("pi-b", fp))
	require.NoError(t, a.RemoveHolder("pi-a"))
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
		for _, key := range []string{caHolderPrefix + "pi-a", caHolderPrefix + "pi-b", caCertSetting, caRootNodePrefix + "pi-a", caRootNodePrefix + "pi-c", caRootSetting} {
			err := a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: key})
			assert.ErrorIs(t, err, ErrUnauthorized, "%s on %s by a member that is not a holder", typ, key)
		}
		// Its own public key it may publish; other settings are not guarded.
		assert.NoError(t, a.GuardWrite("pi-c", replicated.Command{Type: typ, Key: caHolderPrefix + "pi-c"}))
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
