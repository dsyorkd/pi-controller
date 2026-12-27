package storage

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsBusy(t *testing.T) {
	assert.True(t, IsBusy(errors.New("database is locked (5) (SQLITE_BUSY)")))
	assert.True(t, IsBusy(errors.New("wrapped: database is locked (517)")))
	assert.False(t, IsBusy(errors.New("record not found")))
	assert.False(t, IsBusy(nil))
}
