package services

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func isRevoked(t *testing.T, svc *FleetEnrolService, serial string) bool {
	t.Helper()
	r, err := IsRevoked(svc.db.DB(), serial)
	require.NoError(t, err)
	return r
}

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
	assert.False(t, isRevoked(t, svc, SerialOf(oldCert)), "asking did not revoke anything")

	// Replacing is explicit, and revokes the old certificate once the new one is issued.
	_, newPEM := enrolNode(t, svc, "pi-04", "10.0.0.44", "spencer", true)
	newCert, err := certInfo(newPEM)
	require.NoError(t, err)
	assert.True(t, isRevoked(t, svc, SerialOf(oldCert)))
	assert.False(t, isRevoked(t, svc, SerialOf(newCert)))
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
	assert.True(t, isRevoked(t, svc, SerialOf(cert)))
	_, err = svc.ca.SignRenewal(cert, csr)
	assert.ErrorIs(t, err, ErrUnauthorized, "a revoked certificate cannot be renewed")

	// The id is free again, and an id that is not a node id is refused.
	_, err = svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "spencer", false)
	assert.NoError(t, err)
	_, err = svc.RevokeNode("../x")
	assert.ErrorIs(t, err, ErrInvalidInput)
}

// Two tokens made before either is used must not both give a live certificate to
// one id: the second redemption is refused.
func TestTwoTokensForOneIdCannotBothBeRedeemed(t *testing.T) {
	svc := enrolService(t)
	mk := func() (tokenID, mac string, csr []byte) {
		tok, err := svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "spencer", false)
		require.NoError(t, err)
		key, err := ca.NewKey()
		require.NoError(t, err)
		csr, err = ca.NewCSR(key, "pi-04")
		require.NoError(t, err)
		tokenID, mac, err = ca.TokenMAC(tok.Token, csr)
		require.NoError(t, err)
		return
	}
	id1, mac1, csr1 := mk()
	id2, mac2, csr2 := mk() // nothing is issued yet, so this one is allowed too

	_, _, err := svc.Redeem(id1, csr1, mac1)
	require.NoError(t, err)
	_, _, err = svc.Redeem(id2, csr2, mac2)
	require.ErrorIs(t, err, ErrConflict)
	live, err := svc.Issued("pi-04")
	require.NoError(t, err)
	assert.Len(t, live, 1)
}

func TestTwoTokensRedeemedAtTheSameMomentGiveOneCertificate(t *testing.T) {
	svc := enrolService(t)
	type tok struct {
		id, mac string
		csr     []byte
	}
	var toks []tok
	for i := 0; i < 6; i++ {
		tk, err := svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "spencer", false)
		require.NoError(t, err)
		key, _ := ca.NewKey()
		csr, _ := ca.NewCSR(key, "pi-04")
		id, mac, err := ca.TokenMAC(tk.Token, csr)
		require.NoError(t, err)
		toks = append(toks, tok{id, mac, csr})
	}
	var wg sync.WaitGroup
	var won int32
	for _, tk := range toks {
		wg.Add(1)
		go func(tk tok) {
			defer wg.Done()
			if _, _, err := svc.Redeem(tk.id, tk.csr, tk.mac); err == nil {
				atomic.AddInt32(&won, 1)
			}
		}(tk)
	}
	wg.Wait()
	assert.EqualValues(t, 1, won)
	live, err := svc.Issued("pi-04")
	require.NoError(t, err)
	assert.Len(t, live, 1)
}

// When the database cannot say whether a certificate is revoked, the answer is
// an error, and a renewal is refused.
func TestARevocationCheckThatFailsIsAnErrorAndRefusesRenewal(t *testing.T) {
	svc := enrolService(t)
	csr, certPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	cert, err := certInfo(certPEM)
	require.NoError(t, err)
	require.NoError(t, svc.db.DB().Exec("drop table settings").Error)

	_, err = IsRevoked(svc.db.DB(), SerialOf(cert))
	assert.Error(t, err)
	_, err = svc.ca.SignRenewal(cert, csr)
	assert.Error(t, err)
}

// Another serving node that is enrolling the same id at this moment makes this
// redemption wait, and the token is still good afterwards.
func TestEnrolmentIsRefusedWhileAnotherNodeEnrolsTheSameId(t *testing.T) {
	svc := enrolService(t)
	svc.SetReplicator(newApplying(svc.db.DB()))
	tok, err := svc.CreateToken("pi-04", "10.0.0.4", time.Hour, "spencer", false)
	require.NoError(t, err)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-04")
	require.NoError(t, err)
	id, mac, err := ca.TokenMAC(tok.Token, csr)
	require.NoError(t, err)

	require.NoError(t, claimLease(svc.repl, enrolClaimPrefix+"pi-04", "the-other-node", time.Minute))
	_, _, err = svc.Redeem(id, csr, mac)
	require.ErrorIs(t, err, ErrConflict)

	require.NoError(t, claimLease(svc.repl, enrolClaimPrefix+"pi-04", "the-other-node", 0)) // it finished
	_, _, err = svc.Redeem(id, csr, mac)
	require.NoError(t, err, "the token was not used up by the refusal")
	require.NoError(t, claimLease(svc.repl, enrolClaimPrefix+"pi-04", "a-third-node", time.Minute), "the lease was given back")
}
