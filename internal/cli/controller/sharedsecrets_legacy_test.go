package controller

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

// A shared secret sealed by the earlier code (a key made from the raw file) is
// still adopted after an upgrade.
func TestSharedSecretSealedByEarlierCodeStillOpens(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("0123456789abcdef0123\n"), 0o600))

	old, err := legacySecretBox(secretFile)
	require.NoError(t, err)
	box, err := fleetSecretBox(secretFile)
	require.NoError(t, err)
	sealed, err := old.Seal(base64.StdEncoding.EncodeToString([]byte("signing-key")))
	require.NoError(t, err)

	_, err = box.Open(sealed)
	require.Error(t, err, "the new key does not open the old value by itself")

	path := filepath.Join(t.TempDir(), "jwt.secret")
	s := &sharedSecrets{box: box, legacy: old, log: logger.Default()}
	require.NoError(t, s.adopt("shared.jwt", path, sealed))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "signing-key", string(got))
}
