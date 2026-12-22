package services

import (
	"crypto/x509"
	"encoding/pem"
	"testing"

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
