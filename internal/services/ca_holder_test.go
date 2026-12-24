package services

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, a.AddHolder("pi-b"))
	got, err := b.Get()
	require.NoError(t, err)
	assert.Equal(t, root.Fingerprint(), got.Fingerprint())
	assert.Equal(t, []string{"pi-a", "pi-b"}, a.Holders())
	_, err = c.Get()
	assert.ErrorIs(t, err, ErrNotHolder, "pi-c was never given a copy")

	// A node that is not a holder cannot make one, and cannot add a node that never published a key.
	assert.ErrorIs(t, c.AddHolder("pi-b"), ErrNotHolder)
	assert.ErrorIs(t, a.AddHolder("pi-unknown"), ErrNotFound)
}

func TestTheLastHolderCannotBeRemoved(t *testing.T) {
	f := newLifeFixture(t)
	repl := raftOn(t, f.db)
	a := holderNode(t, f.db, repl, "pi-a", true, true)
	b := holderNode(t, f.db, repl, "pi-b", false, true)
	_, err := a.Init("test fleet")
	require.NoError(t, err)

	assert.ErrorIs(t, a.RemoveHolder("pi-a"), ErrConflict, "the only holder")
	require.NoError(t, a.AddHolder("pi-b"))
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
