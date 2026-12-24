package controller

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

func nodeCertAt(t *testing.T, root *ca.CA, id, addr string, ttl time.Duration) *x509.Certificate {
	t.Helper()
	b, err := services.IssueNodeBundle(root, id, addr, ttl)
	require.NoError(t, err)
	blk, _ := pem.Decode(b.CertPEM)
	cert, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	return cert
}

func TestIdentityProblems(t *testing.T) {
	root, err := ca.New(t.TempDir(), "test")
	require.NoError(t, err)
	now := time.Now()
	good := nodeCertAt(t, root, "pi-03", "192.168.4.12", time.Hour*24*300)

	assert.Empty(t, identityProblem(good, "pi-03", "192.168.4.12:7947", now))
	assert.Contains(t, identityProblem(good, "pi-03", "192.168.4.12:7947", now.Add(400*24*time.Hour)), "expired")
	assert.Contains(t, identityProblem(good, "pi-03", "192.168.4.12:7947", now.Add(-48*time.Hour)), "clock")
	assert.Contains(t, identityProblem(good, "pi-03", "192.168.4.99:7947", now), "address")
	assert.Contains(t, identityProblem(good, "pi-04", "192.168.4.12:7947", now), "different node id")
	named := nodeCertAt(t, root, "pi-03", "pi-03.lan", time.Hour*24*300)
	assert.Empty(t, identityProblem(named, "pi-03", "pi-03.lan:7947", now))
	assert.Contains(t, identityProblem(named, "pi-03", "pi-09.lan:7947", now), "address")
}

// The first node holds the root, so it makes itself a new certificate when the
// old one has run out or its address changed. Another node cannot, and is told.
func TestACertificateThatCannotWorkIsFixedOnTheFirstNodeAndReportedOnOthers(t *testing.T) {
	log := logger.Default()
	first := replConfig(t, "pi-03", 18990, true)
	require.NoError(t, makeFirstIdentity(first, tlsDir(first), "pi-03", "127.0.0.1:18990"))
	assert.Empty(t, checkFleetIdentity(first, "pi-03", "127.0.0.1:18990", time.Now(), log), "a good certificate is left alone")

	before, err := os.ReadFile(filepath.Join(tlsDir(first), tlsNodeFile))
	require.NoError(t, err)
	// the address changed
	assert.Empty(t, checkFleetIdentity(first, "pi-03", "127.0.0.1:18990", time.Now().Add(400*24*time.Hour), log), "the first node made a new one")
	after, err := os.ReadFile(filepath.Join(tlsDir(first), tlsNodeFile))
	require.NoError(t, err)
	assert.NotEqual(t, before, after)

	// a node that does not hold the root can only say what to do
	other := replConfig(t, "pi-04", 18991, false)
	root, err := ca.Load(filepath.Join(first.App.DataDir, "ca"))
	require.NoError(t, err)
	b, err := services.IssueNodeBundle(root, "pi-04", "127.0.0.1", services.NodeCertTTL)
	require.NoError(t, err)
	require.NoError(t, writeIdentity(tlsDir(other), b))
	msg := checkFleetIdentity(other, "pi-04", "127.0.0.1:18991", time.Now().Add(400*24*time.Hour), log)
	assert.Contains(t, msg, "expired")
	assert.Contains(t, msg, "pi fleet enrol")
}
