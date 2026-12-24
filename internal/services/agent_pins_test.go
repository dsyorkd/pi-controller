package services

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentPinsRoundTrip(t *testing.T) {
	f := newK3sFixture(t)
	pins := NewAgentPins(f.db)

	_, ok := pins.Pin(3)
	assert.False(t, ok)

	require.NoError(t, pins.SetPin(3, strings.ToUpper(strings.Repeat("ab", 32))))
	got, ok := pins.Pin(3)
	require.True(t, ok)
	assert.Equal(t, strings.Repeat("ab", 32), got, "stored lower-case")

	assert.Error(t, pins.SetPin(3, "short"))
	require.NoError(t, pins.Forget(3))
	_, ok = pins.Pin(3)
	assert.False(t, ok)
}
