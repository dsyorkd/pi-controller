package controller

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

func defaultTLSConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	cfg.App.DataDir = t.TempDir()
	cfg.API.TLSCertFile, cfg.API.TLSKeyFile = config.DefaultTLSCertFile, config.DefaultTLSKeyFile
	cfg.GRPC.TLSCertFile, cfg.GRPC.TLSKeyFile = config.DefaultTLSCertFile, config.DefaultTLSKeyFile
	return cfg
}

func TestServingCertIsMadeWhenTheDefaultFilesAreMissing(t *testing.T) {
	cfg := defaultTLSConfig(t)
	require.NoError(t, ensureServingCert(cfg, logger.Default()))

	want := filepath.Join(cfg.App.DataDir, "tls", "server.crt")
	assert.Equal(t, want, cfg.API.TLSCertFile)
	assert.Equal(t, cfg.API.TLSCertFile, cfg.GRPC.TLSCertFile, "one certificate for both servers")
	_, err := tls.LoadX509KeyPair(cfg.API.TLSCertFile, cfg.API.TLSKeyFile)
	require.NoError(t, err, "the servers can load it")
	info, err := os.Stat(cfg.API.TLSKeyFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// A restart keeps the same certificate, so a saved pin stays valid.
	first, err := agent.FingerprintFile(cfg.API.TLSCertFile)
	require.NoError(t, err)
	again := defaultTLSConfig(t)
	again.App.DataDir = cfg.App.DataDir
	require.NoError(t, ensureServingCert(again, logger.Default()))
	second, err := agent.FingerprintFile(again.API.TLSCertFile)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestServingCertNamesTheHost(t *testing.T) {
	cfg := defaultTLSConfig(t)
	require.NoError(t, ensureServingCert(cfg, logger.Default()))
	raw, err := os.ReadFile(cfg.API.TLSCertFile)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "BEGIN CERTIFICATE")
	names, _ := serverNames()
	assert.Contains(t, names, "localhost")
}

func TestServingCertLeavesExistingFilesAlone(t *testing.T) {
	// A machine whose playbook put a certificate at the default paths keeps it.
	dir := t.TempDir()
	certFile, keyFile, _, err := agent.EnsureSelfSigned(dir)
	require.NoError(t, err)
	before, err := os.ReadFile(certFile)
	require.NoError(t, err)

	cfg := defaultTLSConfig(t)
	cfg.API.TLSCertFile, cfg.API.TLSKeyFile = certFile, keyFile
	cfg.GRPC.TLSCertFile, cfg.GRPC.TLSKeyFile = certFile, keyFile
	require.NoError(t, ensureServingCert(cfg, logger.Default()))
	assert.Equal(t, certFile, cfg.API.TLSCertFile)
	after, err := os.ReadFile(certFile)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.NoDirExists(t, filepath.Join(cfg.App.DataDir, "tls"), "nothing was made")
}

func TestServingCertNeverReplacesChosenPaths(t *testing.T) {
	cfg := defaultTLSConfig(t)
	cfg.API.TLSCertFile = filepath.Join(t.TempDir(), "mine.crt")
	cfg.API.TLSKeyFile = filepath.Join(t.TempDir(), "mine.key")
	err := ensureServingCert(cfg, logger.Default())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mine.crt")
	assert.Contains(t, err.Error(), "does not fall back to plain HTTP")
	assert.Equal(t, filepath.Base(cfg.API.TLSCertFile), "mine.crt", "the setting is unchanged")
	assert.NoDirExists(t, filepath.Join(cfg.App.DataDir, "tls"))
}

func TestServingCertHalfAPairIsAnError(t *testing.T) {
	cfg := defaultTLSConfig(t)
	dir := t.TempDir()
	cert, key, _, err := agent.EnsureSelfSigned(dir)
	require.NoError(t, err)
	require.NoError(t, os.Remove(key))
	cfg.API.TLSCertFile, cfg.API.TLSKeyFile = cert, key
	require.Error(t, ensureServingCert(cfg, logger.Default()), "a missing key is not made up for a certificate that exists")
}

func TestServingCertLeavesDevelopmentPlainHTTPAlone(t *testing.T) {
	cfg := &config.Config{}
	cfg.App.DataDir = t.TempDir()
	require.NoError(t, ensureServingCert(cfg, logger.Default()))
	assert.Empty(t, cfg.API.TLSCertFile)
	assert.NoDirExists(t, filepath.Join(cfg.App.DataDir, "tls"))
}
