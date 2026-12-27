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

func TestIssueForService(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("Home CA")
	require.NoError(t, err)

	out, err := svc.IssueForService("Proxmox", []string{"pve.home.arpa"}, []string{"192.168.4.20"}, 0, nil, "admin")
	require.NoError(t, err)
	assert.Contains(t, out.KeyPEM, "PRIVATE KEY", "the controller made the key and returns it once")
	assert.Contains(t, out.ChainPEM, out.CertPEM, "the full chain starts with the certificate")
	assert.Equal(t, 2, countPEM(out.ChainPEM), "certificate then the CA")

	blk, _ := pem.Decode([]byte(out.CertPEM))
	cert, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	assert.Equal(t, []string{"pve.home.arpa"}, cert.DNSNames)
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, cert.ExtKeyUsage, "server only")
	assert.WithinDuration(t, time.Now().Add(DefaultServiceCertTTL), cert.NotAfter, time.Hour)

	// The key is never kept: the stored request holds only the public CSR and the certificate.
	rs, err := svc.Requests()
	require.NoError(t, err)
	require.Len(t, rs, 1)
	assert.NotContains(t, rs[0].CSR, "PRIVATE KEY")
	assert.NotContains(t, rs[0].Cert, "PRIVATE KEY")

	issued, err := svc.IssuedCerts(time.Now())
	require.NoError(t, err)
	require.Len(t, issued, 1)
	assert.Equal(t, "Proxmox", issued[0].Label)
	assert.InDelta(t, 365, issued[0].DaysLeft, 1)
}

func TestIssueForServiceWithOwnCSRReturnsNoKey(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)
	key, _ := ca.NewKey()
	csr, _ := ca.NewCSR(key, "truenas")
	out, err := svc.IssueForService("TrueNAS", []string{"nas.lan"}, nil, 30*24*time.Hour, csr, "admin")
	require.NoError(t, err)
	assert.Empty(t, out.KeyPEM)
}

func TestIssueForServiceRefusalsLeaveNothingPending(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewCAService(db, t.TempDir())
	_, err := svc.Init("")
	require.NoError(t, err)

	_, err = svc.IssueForService("", []string{"a.lan"}, nil, 0, nil, "admin")
	assert.ErrorIs(t, err, ErrInvalidInput, "needs a label")
	// A public name is outside the root's limits: refused, and not left waiting in the queue.
	_, err = svc.IssueForService("Bank", []string{"www.example.com"}, nil, 0, nil, "admin")
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.IssueForService("Long", []string{"a.lan"}, nil, 900*24*time.Hour, nil, "admin")
	assert.ErrorIs(t, err, ErrInvalidInput, "longer than the cap")
	rs, err := svc.Requests()
	require.NoError(t, err)
	for _, r := range rs {
		assert.NotEqual(t, ca.StatePending, r.State)
	}
	issued, err := svc.IssuedCerts(time.Now())
	require.NoError(t, err)
	assert.Empty(t, issued)
}

func countPEM(s string) int {
	n := 0
	for rest := []byte(s); ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return n
		}
		n++
	}
}
