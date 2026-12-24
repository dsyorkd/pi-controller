package services

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func enrolNode(t *testing.T, svc *FleetEnrolService, id, addr, by string, replace bool) (csr, certPEM []byte) {
	t.Helper()
	tok, err := svc.CreateToken(id, addr, time.Hour, by, replace)
	require.NoError(t, err)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err = ca.NewCSR(key, id)
	require.NoError(t, err)
	tokenID, mac, err := ca.TokenMAC(tok.Token, csr)
	require.NoError(t, err)
	_, certPEM, err = svc.Redeem(tokenID, csr, mac)
	require.NoError(t, err)
	return csr, certPEM
}

func TestIssuingAFleetCertificateIsRecordedWithWhoAskedForIt(t *testing.T) {
	svc := enrolService(t)
	_, certPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	cert, err := certInfo(certPEM)
	require.NoError(t, err)

	got, err := svc.Issued("pi-04")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, SerialOf(cert), got[0].Serial)
	assert.Equal(t, "spencer", got[0].By)
	assert.Equal(t, "10.0.0.4", got[0].Address)
	assert.WithinDuration(t, cert.NotAfter, got[0].Expires, time.Second)
}

func TestAnIdThatHasACertificateNeedsAnExplicitReplace(t *testing.T) {
	svc := enrolService(t)
	_, oldPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	oldCert, err := certInfo(oldPEM)
	require.NoError(t, err)

	_, err = svc.CreateToken("pi-04", "10.0.0.44", time.Hour, "mallory", false)
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "spencer", "the refusal says who holds it")
	assert.False(t, IsRevoked(svc.db.DB(), SerialOf(oldCert)), "asking did not revoke anything")

	// Replacing is explicit, and revokes the old certificate once the new one is issued.
	_, newPEM := enrolNode(t, svc, "pi-04", "10.0.0.44", "spencer", true)
	newCert, err := certInfo(newPEM)
	require.NoError(t, err)
	assert.True(t, IsRevoked(svc.db.DB(), SerialOf(oldCert)))
	assert.False(t, IsRevoked(svc.db.DB(), SerialOf(newCert)))
	live, err := svc.Issued("pi-04")
	require.NoError(t, err)
	require.Len(t, live, 1)
	assert.Equal(t, SerialOf(newCert), live[0].Serial)
}

func TestRemovingANodeRevokesItsCertificatesAndItCannotRenew(t *testing.T) {
	svc := enrolService(t)
	csr, certPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	cert, err := certInfo(certPEM)
	require.NoError(t, err)

	// While valid it can renew, and the renewal is recorded.
	_, err = svc.ca.SignRenewal(cert, csr)
	require.NoError(t, err)
	live, err := svc.Issued("pi-04")
	require.NoError(t, err)
	assert.Len(t, live, 2)

	n, err := svc.RevokeNode("pi-04")
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.True(t, IsRevoked(svc.db.DB(), SerialOf(cert)))
	_, err = svc.ca.SignRenewal(cert, csr)
	assert.ErrorIs(t, err, ErrUnauthorized, "a revoked certificate cannot be renewed")

	// The id is free again, and an id that is not a node id is refused.
	_, err = svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "spencer", false)
	assert.NoError(t, err)
	_, err = svc.RevokeNode("../x")
	assert.ErrorIs(t, err, ErrInvalidInput)
}
