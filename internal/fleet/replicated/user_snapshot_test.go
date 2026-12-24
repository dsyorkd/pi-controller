package replicated

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func version(t *testing.T, s UserStore, name string) int {
	t.Helper()
	var u models.User
	require.NoError(t, s.DB.Where("username = ?", name).First(&u).Error)
	return u.TokenVersion
}

// Restoring an older snapshot over the very same account must not lower its
// token version, or sessions that were revoked since would work again.
func TestAnOlderSnapshotOfTheSameAccountCannotReviveSessions(t *testing.T) {
	s := userStoreForTest(t)
	at := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	require.NoError(t, s.Apply(Command{Type: CmdUserUpsert, Now: at, User: &UserRecord{Username: "a", PasswordHash: "h", Role: "admin", TokenVersion: 3}}))
	oldSnapshot, err := s.Snapshot() // the account as it was, at version 3
	require.NoError(t, err)

	// sessions are revoked: the version moves on
	require.NoError(t, s.Apply(Command{Type: CmdUserUpsert, Now: at, User: &UserRecord{Username: "a", PasswordHash: "h", Role: "admin", TokenVersion: 900}}))
	require.Equal(t, 900, version(t, s, "a"))

	require.NoError(t, s.Restore(oldSnapshot))
	assert.Equal(t, 900, version(t, s, "a"), "the same account keeps the higher version")
}

// A different account that happens to share the username is unrelated: its
// version is taken as it is, even when lower.
func TestASnapshotOfARecreatedAccountSetsItsOwnVersion(t *testing.T) {
	s := userStoreForTest(t)
	require.NoError(t, s.Apply(Command{Type: CmdUserUpsert, Now: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC),
		User: &UserRecord{Username: "a", PasswordHash: "h", Role: "admin", TokenVersion: 900}}))

	other := []UserRecord{{Username: "a", PasswordHash: "x", Role: "admin", TokenVersion: 17, CreatedMs: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).UnixMilli()}}
	data, err := json.Marshal(other)
	require.NoError(t, err)
	require.NoError(t, s.Restore(data))
	assert.Equal(t, 17, version(t, s, "a"))
}

// Every node must end up with the same creation time for an account, or two
// nodes would disagree about whether a snapshot describes it.
func TestAnAccountHasTheSameIdentityOnEveryNode(t *testing.T) {
	a, b := userStoreForTest(t), userStoreForTest(t)
	cmd := Command{Type: CmdUserUpsert, Now: time.Date(2026, 12, 24, 1, 2, 3, 456789000, time.UTC),
		User: &UserRecord{Username: "a", PasswordHash: "h", Role: "admin", TokenVersion: 3}}
	require.NoError(t, a.Apply(cmd))
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, b.Apply(cmd))

	var ua, ub models.User
	require.NoError(t, a.DB.Where("username = ?", "a").First(&ua).Error)
	require.NoError(t, b.DB.Where("username = ?", "a").First(&ub).Error)
	assert.Equal(t, ua.CreatedAt.UnixMilli(), ub.CreatedAt.UnixMilli())

	// and a snapshot from one restores onto the other as the same account
	snap, err := a.Snapshot()
	require.NoError(t, err)
	require.NoError(t, b.Apply(Command{Type: CmdUserUpsert, Now: cmd.Now, User: &UserRecord{Username: "a", PasswordHash: "h", Role: "admin", TokenVersion: 50}}))
	require.NoError(t, b.Restore(snap))
	assert.Equal(t, 50, version(t, b, "a"))
}

// An account made before replication has a different creation time on each node.
// The first record that names one adopts it everywhere, and from then on an
// older snapshot cannot lower the version on any node.
func TestAccountsFromBeforeReplicationConvergeOnOneCreationTime(t *testing.T) {
	a, b := userStoreForTest(t), userStoreForTest(t)
	require.NoError(t, a.Apply(Command{Type: CmdUserUpsert, Now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		User: &UserRecord{Username: "u", PasswordHash: "h", Role: "admin", TokenVersion: 5}}))
	require.NoError(t, b.Apply(Command{Type: CmdUserUpsert, Now: time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC),
		User: &UserRecord{Username: "u", PasswordHash: "h", Role: "admin", TokenVersion: 8}}))

	snapA, err := a.Snapshot() // the log's first record of the account, from node a
	require.NoError(t, err)
	require.NoError(t, b.Restore(snapA))

	created := func(s UserStore) int64 {
		var u models.User
		require.NoError(t, s.DB.Where("username = ?", "u").First(&u).Error)
		return u.CreatedAt.UnixMilli()
	}
	assert.Equal(t, created(a), created(b), "both nodes now agree on the account's creation time")

	// sessions are revoked on b, then an old snapshot is restored
	require.NoError(t, b.Apply(Command{Type: CmdUserUpsert, Now: time.Now(),
		User: &UserRecord{Username: "u", PasswordHash: "h", Role: "admin", TokenVersion: 700}}))
	require.NoError(t, b.Restore(snapA))
	assert.Equal(t, 700, version(t, b, "u"))
}
