package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func TestTheDummyHashIsMadeOnceAndIsAValidHash(t *testing.T) {
	var l lazyHash
	assert.False(t, l.made(), "nothing is hashed until a login needs it")
	first := l.get()
	assert.True(t, l.made())
	assert.Equal(t, first, l.get(), "the same hash is reused, not made again")
	assert.NoError(t, bcrypt.CompareHashAndPassword(first, []byte("pi-controller-dummy")))
}

// The first login of any kind makes the hash, so a request for an unknown name
// is never the one that takes longer.
func TestTheFirstLoginOfAKnownUserMakesTheDummyHash(t *testing.T) {
	svc, _ := newAuthFixture(t)
	require.False(t, svc.dummy.made())
	_, err := svc.Login("admin", "initial-admin-pw")
	require.NoError(t, err)
	assert.True(t, svc.dummy.made(), "made before the user was even looked up")
}

func TestAnUnknownNameStillGetsNothingButUnauthorized(t *testing.T) {
	svc, _ := newAuthFixture(t)
	_, err := svc.Login("nobody", "whatever-password")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.True(t, svc.dummy.made())
}
