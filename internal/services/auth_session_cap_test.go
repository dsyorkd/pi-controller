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
