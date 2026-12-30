package services

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheSecretKeyIsWrittenOnceAndOnlyTheOwnerCanReadIt(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "sub", "secrets.key")
	_, err := NewSecretBox(key)
	require.NoError(t, err)
	st, err := os.Stat(key)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	assert.EqualValues(t, 32, st.Size())
	ents, err := os.ReadDir(filepath.Dir(key))
	require.NoError(t, err)
	assert.Len(t, ents, 1, "no temporary file is left beside the key")
}

func TestACopyOfTheKeyLeftByACrashedFirstStartIsRemoved(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "secrets.key")
	left := filepath.Join(dir, ".secrets.key.tmp-4242")
	require.NoError(t, os.WriteFile(left, make([]byte, 32), 0o600))
	_, err := NewSecretBox(key)
	require.NoError(t, err)
	_, err = os.Stat(left)
	assert.True(t, os.IsNotExist(err))
}
