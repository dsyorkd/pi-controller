package services

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretBox_RoundTripAndPersistentKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	box, err := NewSecretBox(path)
	require.NoError(t, err)
	sealed, err := box.Seal("hunter2")
	require.NoError(t, err)
	assert.NotContains(t, sealed, "hunter2")
	assert.Contains(t, sealed, "enc:v1:")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	again, err := NewSecretBox(path) // a restart reads the same key
	require.NoError(t, err)
	plain, err := again.Open(sealed)
	require.NoError(t, err)
	assert.Equal(t, "hunter2", plain)
}

func TestSecretBox_RejectsTamperingAndOtherKeys(t *testing.T) {
	box, err := NewSecretBox("")
	require.NoError(t, err)
	sealed, err := box.Seal("secret")
	require.NoError(t, err)

	_, err = box.Open(sealed[:len(sealed)-4] + "AAAA")
	assert.Error(t, err)
	_, err = box.Open("plaintext")
	assert.Error(t, err)

	other, err := NewSecretBox("")
	require.NoError(t, err)
	_, err = other.Open(sealed)
	assert.Error(t, err)
}
