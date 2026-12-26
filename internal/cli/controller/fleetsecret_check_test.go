package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

func secretFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fleet.secret")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestANewFleetRefusesAWeakSecretButAnExistingOneKeepsStarting(t *testing.T) {
	log := logger.Default()
	weak := secretFile(t, "short")
	strong := secretFile(t, "0123456789abcdef0123456789abcdef")

	err := checkFleetSecret(weak, true, log)
	require.Error(t, err, "a new fleet must not start on a weak secret")
	assert.Contains(t, err.Error(), "pi fleet secret")
	assert.NoError(t, checkFleetSecret(strong, true, log))

	assert.NoError(t, checkFleetSecret(weak, false, log), "a fleet that already runs on a weak secret is not locked out by an upgrade")
	assert.NoError(t, checkFleetSecret(strong, false, log))

	assert.Error(t, checkFleetSecret(filepath.Join(t.TempDir(), "missing"), false, log), "an unreadable secret is still an error")
	assert.Error(t, checkFleetSecret(secretFile(t, "  \n"), false, log), "an empty secret is still an error")
}
