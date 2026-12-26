package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadWith(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte("app:\n  data_dir: "+dir+"\n"+yaml), 0o600))
	return Load(path)
}

func TestSignInOffIsRefusedOnAnAddressOtherMachinesCanReach(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "192.168.1.5", "::", ""} {
		_, err := loadWith(t, "api:\n  host: '"+host+"'\n  auth_enabled: false\n")
		require.Error(t, err, host)
		assert.Contains(t, err.Error(), "api.auth_enabled", host)
		assert.Contains(t, err.Error(), "api.host", host)
	}
}

func TestSignInOffIsAllowedOnLoopbackAndSignInOnIsAllowedAnywhere(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "[::1]"} {
		_, err := loadWith(t, "api:\n  host: '"+host+"'\n  auth_enabled: false\n")
		assert.NoError(t, err, host)
	}
	cfg, err := loadWith(t, "api:\n  host: 0.0.0.0\n")
	require.NoError(t, err)
	assert.True(t, cfg.API.AuthEnabled)
}
