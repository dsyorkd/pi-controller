package replicated

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func userStoreForTest(t *testing.T) UserStore {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "pi.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return UserStore{DB: db.DB()}
}

func upsert(s UserStore, name, role string, disabled bool, ver int) error {
	return s.Apply(Command{Type: CmdUserUpsert, User: &UserRecord{Username: name, PasswordHash: "h", Role: role, Disabled: disabled, TokenVersion: ver}})
}

func TestTheLastEnabledAdminCannotBeRemovedByTheLog(t *testing.T) {
	s := userStoreForTest(t)
	require.NoError(t, upsert(s, "a", "admin", false, 0))
	assert.ErrorIs(t, upsert(s, "a", "viewer", false, 1), ErrLastAdmin)
	assert.ErrorIs(t, upsert(s, "a", "admin", true, 1), ErrLastAdmin)
	assert.ErrorIs(t, s.Apply(Command{Type: CmdUserDelete, Key: "a"}), ErrLastAdmin)

	require.NoError(t, upsert(s, "b", "admin", false, 0))
	// Two demotions in the log: the first applies, the second is refused.
	require.NoError(t, upsert(s, "a", "viewer", false, 1))
	assert.ErrorIs(t, upsert(s, "b", "viewer", false, 1), ErrLastAdmin)
	assert.ErrorIs(t, s.Apply(Command{Type: CmdUserDelete, Key: "b"}), ErrLastAdmin)
	// Non-admins are free to change.
	require.NoError(t, s.Apply(Command{Type: CmdUserDelete, Key: "a"}))
}

func TestAnOlderRecordCannotLowerTheTokenVersion(t *testing.T) {
	s := userStoreForTest(t)
	require.NoError(t, upsert(s, "a", "admin", false, 5))
	require.NoError(t, upsert(s, "a", "admin", false, 2))
	var u models.User
	require.NoError(t, s.DB.Where("username = ?", "a").First(&u).Error)
	assert.Equal(t, 5, u.TokenVersion)
}

func TestASnapshotSetsTheVersionExactly(t *testing.T) {
	s := userStoreForTest(t)
	require.NoError(t, upsert(s, "a", "admin", false, 900))
	// A recreated account of the same name with a lower random version.
	snap := []byte(`[{"username":"a","password_hash":"h","role":"admin","token_version":17}]`)
	require.NoError(t, s.Restore(snap))
	var u models.User
	require.NoError(t, s.DB.Where("username = ?", "a").First(&u).Error)
	assert.Equal(t, 17, u.TokenVersion)
}

func TestAGuardedNodeUpsertRefusesAKnownMACInTheApplyStep(t *testing.T) {
	s := NodeStore{DB: userStoreForTest(t).DB}
	id := NodeIdentity{Name: "pi", IPAddress: "10.0.0.1", MACAddress: "aa:bb:cc:00:00:01", Guard: true}
	require.NoError(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &id}), "a new node is fine")
	id.Name, id.IPAddress = "evil", "10.9.9.9"
	assert.ErrorIs(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &id}), ErrKnownNode)
	id.Replace = true
	require.NoError(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &id}))
	var n models.Node
	require.NoError(t, s.DB.Where("mac_address = ?", id.MACAddress).First(&n).Error)
	assert.Equal(t, "evil", n.Name)
}

func TestAReplacementMarksTheNodeTLSOnlyInTheSameWriteAndARefusalDoesNot(t *testing.T) {
	s := NodeStore{DB: userStoreForTest(t).DB}
	id := NodeIdentity{Name: "pi", IPAddress: "10.0.0.1", MACAddress: "aa:bb:cc:00:00:02", Guard: true}
	require.NoError(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &id}))

	refused := NodeIdentity{Name: "evil", IPAddress: "10.9.9.9", MACAddress: "aa:bb:cc:00:00:02", Guard: true, TLSOnly: true}
	assert.ErrorIs(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &refused}), ErrKnownNode)
	var n models.Node
	require.NoError(t, s.DB.Where("mac_address = ?", id.MACAddress).First(&n).Error)
	assert.False(t, n.TLSOnly, "a refused write leaves the node unmarked")
	assert.Equal(t, "pi", n.Name)

	replaced := NodeIdentity{Name: "pi", IPAddress: "10.0.0.5", MACAddress: id.MACAddress, Guard: true, Replace: true, TLSOnly: true}
	require.NoError(t, s.Apply(Command{Type: CmdNodeUpsert, Node: &replaced}))
	require.NoError(t, s.DB.Where("mac_address = ?", id.MACAddress).First(&n).Error)
	assert.True(t, n.TLSOnly)
	snap, err := s.Snapshot()
	require.NoError(t, err)
	assert.Contains(t, string(snap), `"tls_only":true`, "snapshots carry the marker")
}
