package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/crypto/bcrypt"
)

func TestTheDummyHashIsMadeOnceAndIsAValidHash(t *testing.T) {
	first := dummyHash()
	assert.Equal(t, first, dummyHash(), "the same hash is reused, not made again")
	assert.NoError(t, bcrypt.CompareHashAndPassword(first, []byte("pi-controller-dummy")))
}
