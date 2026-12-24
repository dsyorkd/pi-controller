package services

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func TestANodeBundleIsANodeIdentityIssuedByTheRoot(t *testing.T) {
	root, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	b, err := IssueNodeBundle(root, "pi-04", "10.0.0.4:7947", NodeCertTTL)
	require.NoError(t, err)

	blk, _ := pem.Decode(b.CertPEM)
	cert, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	id, ok := ca.NodeID(cert)
	assert.True(t, ok)
	assert.Equal(t, "pi-04", id)
	assert.Equal(t, "10.0.0.4", cert.IPAddresses[0].String())

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(b.CAPEM))
	_, err = cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	assert.NoError(t, err)

	_, err = IssueNodeBundle(root, "", "10.0.0.4", NodeCertTTL)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestNodeIdsAndAddressesAreChecked(t *testing.T) {
	root, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	for _, id := range []string{"", "pi 04", "pi/04", "../x", "pi-04\n", "-pi", "a?b", "é", string(make([]byte, 64))} {
		_, err := IssueNodeBundle(root, id, "10.0.0.4", NodeCertTTL)
		assert.ErrorIs(t, err, ErrInvalidInput, "id %q", id)
	}
	for _, addr := range []string{"", "pi 04", "-bad.example", "a..b", "host/with/slash", "x@y", "10.0.0.4:notaport/x"} {
		_, err := IssueNodeBundle(root, "pi-04", addr, NodeCertTTL)
		assert.ErrorIs(t, err, ErrInvalidInput, "address %q", addr)
	}
	for _, ok := range [][2]string{{"pi-04", "10.0.0.4"}, {"Pi_04.lab", "pi-04.fleet.lan"}, {"n1", "[fe80::1]:7947"}, {"n1", "pi-04:7947"}} {
		_, err := IssueNodeBundle(root, ok[0], ok[1], NodeCertTTL)
		assert.NoError(t, err, "%v", ok)
	}
}

func TestNodeBundleFromAConstrainedRootDropsAHostNameItCannotSign(t *testing.T) {
	root, err := ca.NewConstrained(t.TempDir(), "", ca.DefaultConstraints())
	require.NoError(t, err)

	b, err := IssueNodeBundle(root, "pi-03", "pi-03:9443", time.Hour)
	require.NoError(t, err, "a bare host name must not stop a node from enrolling")
	cert := parseCertPEM(t, b.CertPEM)
	assert.Empty(t, cert.DNSNames)
	id, ok := ca.NodeID(cert)
	require.True(t, ok)
	assert.Equal(t, "pi-03", id)

	b, err = IssueNodeBundle(root, "pi-04", "pi-04.local:9443", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []string{"pi-04.local"}, parseCertPEM(t, b.CertPEM).DNSNames)

	_, err = IssueNodeBundle(root, "pi-05", "8.8.8.8:9443", time.Hour)
	assert.ErrorIs(t, err, ErrInvalidInput, "a public address is outside the root's constraints")
}

func parseCertPEM(t *testing.T, p []byte) *x509.Certificate {
	t.Helper()
	blk, _ := pem.Decode(p)
	require.NotNil(t, blk)
	c, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	return c
}
