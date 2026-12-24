package services

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

func newAuthFixture(t *testing.T) (*AuthService, *middleware.AuthManager) {
	t.Helper()
	db, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	log := logger.Default()
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	svc := NewAuthService(storage.NewForTestWithDB(db, log), am, log)
	_, err = svc.EnsureAdmin("initial-admin-pw")
	require.NoError(t, err)
	return svc, am
}

func alive(t *testing.T, am *middleware.AuthManager, token string) bool {
	t.Helper()
	claims, err := am.ValidateToken(token)
	require.NoError(t, err)
	_, ok := am.CheckSession(claims)
	return ok
}

func TestChangePasswordEndsOtherSessions(t *testing.T) {
	svc, am := newAuthFixture(t)
	old, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	assert.True(t, alive(t, am, old.AccessToken))

	_, err = svc.ChangePassword(old.User.Username, old.User.ID, "wrong", "a-new-password-1")
	assert.ErrorIs(t, err, ErrUnauthorized)
	_, err = svc.ChangePassword(old.User.Username, old.User.ID, "initial-admin-pw", "short")
	assert.ErrorIs(t, err, ErrInvalidInput)

	fresh, err := svc.ChangePassword(old.User.Username, old.User.ID, "initial-admin-pw", "a-new-password-1")
	require.NoError(t, err)
	assert.False(t, alive(t, am, old.AccessToken), "old access token must stop working")
	_, err = svc.Refresh(old.RefreshToken)
	assert.ErrorIs(t, err, ErrUnauthorized, "old refresh token must stop working")
	assert.True(t, alive(t, am, fresh.AccessToken))
	_, err = svc.Login("admin", "initial-admin-pw")
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestLogoutEndsEverySession(t *testing.T) {
	svc, am := newAuthFixture(t)
	a, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	b, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	require.NoError(t, svc.Logout(a.User.Username, a.User.ID))
	assert.False(t, alive(t, am, a.AccessToken))
	assert.False(t, alive(t, am, b.AccessToken))
	_, err = svc.Refresh(b.RefreshToken)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestUserManagement(t *testing.T) {
	svc, am := newAuthFixture(t)
	admin, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)

	_, err = svc.CreateUser("bad name", "long-enough-pw", "viewer")
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.CreateUser("ops", "long-enough-pw", "root")
	assert.ErrorIs(t, err, ErrInvalidInput)
	ops, err := svc.CreateUser("ops", "long-enough-pw", "operator")
	require.NoError(t, err)
	_, err = svc.CreateUser("ops", "long-enough-pw", "operator")
	assert.ErrorIs(t, err, ErrAlreadyExists)

	opsLogin, err := svc.Login("ops", "long-enough-pw")
	require.NoError(t, err)
	claims, _ := am.ValidateToken(opsLogin.AccessToken)
	role, ok := am.CheckSession(claims)
	require.True(t, ok)
	assert.Equal(t, "operator", role)

	// A role change applies to existing tokens at once, and ends the session.
	viewer := "viewer"
	_, err = svc.UpdateUser(ops.ID, UserChanges{Role: &viewer})
	require.NoError(t, err)
	assert.False(t, alive(t, am, opsLogin.AccessToken))

	disabled := true
	_, err = svc.UpdateUser(ops.ID, UserChanges{Disabled: &disabled})
	require.NoError(t, err)
	_, err = svc.Login("ops", "long-enough-pw")
	assert.ErrorIs(t, err, ErrUnauthorized)

	// The last enabled admin cannot be demoted, disabled or deleted.
	assert.ErrorIs(t, svc.DeleteUser(admin.User.ID), ErrConflict)
	_, err = svc.UpdateUser(admin.User.ID, UserChanges{Role: &viewer})
	assert.ErrorIs(t, err, ErrConflict)
	_, err = svc.UpdateUser(admin.User.ID, UserChanges{Disabled: &disabled})
	assert.ErrorIs(t, err, ErrConflict)

	require.NoError(t, svc.DeleteUser(ops.ID))
}

func TestAdminsDemotingEachOtherNeverLeavesNoAdmin(t *testing.T) {
	svc, _ := newAuthFixture(t)
	a, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	b, err := svc.CreateUser("admin2", "long-enough-pw", "admin")
	require.NoError(t, err)

	viewer := "viewer"
	for round := 0; round < 20; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = svc.UpdateUser(a.User.ID, UserChanges{Role: &viewer}) }()
		go func() { defer wg.Done(); _, _ = svc.UpdateUser(b.ID, UserChanges{Role: &viewer}) }()
		wg.Wait()

		users, err := svc.ListUsers()
		require.NoError(t, err)
		admins := 0
		for _, u := range users {
			if u.Role == "admin" && !u.Disabled {
				admins++
			}
		}
		require.GreaterOrEqual(t, admins, 1, "round %d left no admin", round)

		// Put both back for the next round.
		admin := "admin"
		for _, id := range []uint{a.User.ID, b.ID} {
			_, err := svc.UpdateUser(id, UserChanges{Role: &admin})
			require.NoError(t, err)
		}
	}
}

func TestOwnPasswordChangeAndLogoutDoNotUndoADisable(t *testing.T) {
	svc, _ := newAuthFixture(t)
	u, err := svc.CreateUser("ops", "long-enough-pw", "operator")
	require.NoError(t, err)
	login, err := svc.Login("ops", "long-enough-pw")
	require.NoError(t, err)

	disabled := true
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); _, _ = svc.UpdateUser(u.ID, UserChanges{Disabled: &disabled}) }()
	go func() {
		defer wg.Done()
		_, _ = svc.ChangePassword("ops", login.User.ID, "long-enough-pw", "another-long-pw-1")
	}()
	go func() { defer wg.Done(); _ = svc.Logout("ops", login.User.ID) }()
	wg.Wait()

	after, err := svc.userByID(u.ID)
	require.NoError(t, err)
	assert.True(t, after.Disabled, "the disable must survive the user's own writes")
}

func TestRevokingSessionsNotifiesTheHook(t *testing.T) {
	svc, _ := newAuthFixture(t)
	var got []string
	svc.OnRevoked = func(name string) { got = append(got, name) }
	u, err := svc.CreateUser("ops", "long-enough-pw", "operator")
	require.NoError(t, err)
	require.NoError(t, svc.Logout("ops", u.ID))
	assert.Equal(t, []string{"ops"}, got)
}

func TestARecreatedAccountDoesNotInheritOldTokens(t *testing.T) {
	svc, am := newAuthFixture(t)
	u, err := svc.CreateUser("ops", "long-enough-pw", "operator")
	require.NoError(t, err)
	old, err := svc.Login("ops", "long-enough-pw")
	require.NoError(t, err)
	require.NoError(t, svc.DeleteUser(u.ID))
	assert.False(t, alive(t, am, old.AccessToken))

	_, err = svc.CreateUser("ops", "long-enough-pw", "admin")
	require.NoError(t, err)
	assert.False(t, alive(t, am, old.AccessToken), "an old token must not work for a new account of the same name")
	_, err = svc.Refresh(old.RefreshToken)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

type nopReplicator struct{}

func (nopReplicator) Replicate(replicated.Command) error { return nil }

func TestTokensWithoutAnAccountNameAreRefusedInAFleet(t *testing.T) {
	svc, am := newAuthFixture(t)
	adminRow, err := svc.userByID(1)
	require.NoError(t, err)
	idOnly, err := am.GenerateSessionToken("1", "", "admin", middleware.TokenTypeAccess, adminRow.TokenVersion)
	require.NoError(t, err)
	assert.True(t, alive(t, am, idOnly), "without replication an ID-only token still works")

	svc.SetReplicator(nopReplicator{})
	assert.False(t, alive(t, am, idOnly), "in a fleet it must not")
	named, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	assert.True(t, alive(t, am, named.AccessToken))
}
