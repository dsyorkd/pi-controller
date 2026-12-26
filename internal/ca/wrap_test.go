package ca

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAValueSealedToAKeyOpensOnlyForThatKeyAndUse(t *testing.T) {
	a, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)
	b, err := LoadOrCreateHolderKey(t.TempDir())
	require.NoError(t, err)

	blob, err := SealToPublic(a.Public(), []byte("wrap|node-1"), []byte("the-new-secret"))
	require.NoError(t, err)
	assert.NotContains(t, string(blob), "the-new-secret")

	got, err := a.OpenSealed([]byte("wrap|node-1"), blob)
	require.NoError(t, err)
	assert.Equal(t, "the-new-secret", string(got))

	_, err = b.OpenSealed([]byte("wrap|node-1"), blob)
	assert.Error(t, err, "another member's key does not open it")
	_, err = a.OpenSealed([]byte("wrap|node-2"), blob)
	assert.Error(t, err, "a value sealed for one member does not open as another's")
	_, err = a.OpenSealed([]byte("wrap|node-1"), blob[:20])
	assert.Error(t, err)
	_, err = SealToPublic([]byte("short"), nil, []byte("x"))
	assert.Error(t, err)
}
