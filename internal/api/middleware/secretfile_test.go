package middleware

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureSecretFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("creates a 0600 file and keeps it on the second call", func(t *testing.T) {
		path := filepath.Join(dir, "jwt.secret")
		require.NoError(t, EnsureSecretFile(path))

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		first, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, EnsureSecretFile(path))
		second, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, first, second, "existing secret must not be regenerated")
	})

	t.Run("rejects a directory", func(t *testing.T) {
		assert.Error(t, EnsureSecretFile(dir))
	})

	t.Run("rejects a group/world-readable file", func(t *testing.T) {
		path := filepath.Join(dir, "loose.secret")
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
		assert.Error(t, EnsureSecretFile(path))
	})
}
