package services

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestAnAccountKeepsOnlyItsNewestSessions(t *testing.T) {
	svc, _ := newAuthFixture(t)
	var user models.User
	require.NoError(t, svc.db.DB().Where("username = ?", "admin").First(&user).Error)
	for i := 0; i < maxSessionsPerUser+5; i++ {
		_, err := svc.newSession(&user)
		require.NoError(t, err)
		time.Sleep(time.Millisecond) // created_at orders them
	}
	var n int64
	require.NoError(t, svc.db.DB().Model(&models.Session{}).Count(&n).Error)
	assert.EqualValues(t, maxSessionsPerUser, n)
}

func TestSessionsThatEndedADayAgoAreDropped(t *testing.T) {
	svc, _ := newAuthFixture(t)
	var user models.User
	require.NoError(t, svc.db.DB().Where("username = ?", "admin").First(&user).Error)
	old, err := svc.newSession(&user)
	require.NoError(t, err)
	gone := time.Now().Add(-48 * time.Hour)
	require.NoError(t, svc.db.DB().Model(&models.Session{}).Where("id = ?", old.ID).Update("revoked_at", gone).Error)
	_, err = svc.newSession(&user)
	require.NoError(t, err)
	var n int64
	require.NoError(t, svc.db.DB().Model(&models.Session{}).Where("id = ?", old.ID).Count(&n).Error)
	assert.Zero(t, n)
}

func TestDeletingAnAccountDeletesItsSessions(t *testing.T) {
	svc, _ := newAuthFixture(t)
	_, err := svc.CreateUser("second", "long-enough-password", "viewer")
	require.NoError(t, err)
	var user models.User
	require.NoError(t, svc.db.DB().Where("username = ?", "second").First(&user).Error)
	_, err = svc.newSession(&user)
	require.NoError(t, err)

	require.NoError(t, svc.DeleteUser(user.ID))
	var n int64
	require.NoError(t, svc.db.DB().Model(&models.Session{}).Where("username = ?", "second").Count(&n).Error)
	assert.Zero(t, n)
}

func TestARefreshTokenThatIsNoLongerCurrentIsRefused(t *testing.T) {
	svc, am := newAuthFixture(t)
	pair, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	claims, err := am.ValidateToken(pair.RefreshToken)
	require.NoError(t, err)
	// The session has moved on to a different token.
	require.NoError(t, svc.db.DB().Model(&models.Session{}).Where("id = ?", claims.SessionID).Update("current_jti", "somebody-else").Error)

	var sess models.Session
	require.NoError(t, svc.db.DB().First(&sess, "id = ?", claims.SessionID).Error)
	assert.Equal(t, "somebody-else", sess.CurrentJTI)
	_, err = svc.Refresh(pair.RefreshToken) // its token no longer names the current one, and is not the previous one
	assert.ErrorIs(t, err, ErrUnauthorized)
}
