package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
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

	_, err = svc.ChangePassword(old.User.ID, "wrong", "a-new-password-1")
	assert.ErrorIs(t, err, ErrUnauthorized)
	_, err = svc.ChangePassword(old.User.ID, "initial-admin-pw", "short")
	assert.ErrorIs(t, err, ErrInvalidInput)

	fresh, err := svc.ChangePassword(old.User.ID, "initial-admin-pw", "a-new-password-1")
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
	require.NoError(t, svc.Logout(a.User.ID))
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
