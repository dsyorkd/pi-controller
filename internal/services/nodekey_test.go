package services

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// signedFor makes a certificate for a node id with a key the fleet never admitted, signed by the fleet's own root:
// what someone holding a copy of the root key could do.
func signedFor(t *testing.T, svc *FleetEnrolService, id, addr string) *x509.Certificate {
	t.Helper()
	root, err := svc.ca.Get()
	require.NoError(t, err)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, id)
	require.NoError(t, err)
	opts, err := nodeSignOptions(root, id, addr, NodeCertTTL)
	require.NoError(t, err)
	pemBytes, err := root.Sign(csr, opts)
	require.NoError(t, err)
	return parseCertPEM(t, pemBytes)
}

func TestACertificateForANodeWithAnotherKeyIsRefusedWhoeverSignedIt(t *testing.T) {
	svc := enrolService(t)
	csr, certPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	genuine := parseCertPEM(t, certPEM)
	require.NoError(t, CheckNodeKey(svc.db.DB(), genuine), "the admitted key is accepted")

	forged := signedFor(t, svc, "pi-04", "10.0.0.4")
	err := CheckNodeKey(svc.db.DB(), forged)
	require.ErrorIs(t, err, replicated.ErrKeyNotAdmitted, "the same id with another key is refused although the root signed it")

	// The same key issued again (a new root re-issues each leaf with its key) needs nothing.
	root, rerr := svc.ca.Get()
	require.NoError(t, rerr)
	opts, oerr := nodeSignOptions(root, "pi-04", "10.0.0.4", NodeCertTTL)
	require.NoError(t, oerr)
	again, serr := root.Sign(csr, opts)
	require.NoError(t, serr)
	require.NoError(t, CheckNodeKey(svc.db.DB(), parseCertPEM(t, again)))
}

func TestANodeWithoutAPinPassesUntilPinsAreRequired(t *testing.T) {
	svc := enrolService(t)
	stranger := signedFor(t, svc, "pi-09", "10.0.0.9")
	require.NoError(t, CheckNodeKey(svc.db.DB(), stranger), "nothing is pinned for it and pins are not required")
	require.NoError(t, svc.db.DB().Create(&models.Setting{Key: NodeKeysRequiredKey, Value: "1"}).Error)
	require.ErrorIs(t, CheckNodeKey(svc.db.DB(), stranger), replicated.ErrKeyNotAdmitted)
}

func TestARenewalMovesThePinAndRefusesACallerWithAnotherKey(t *testing.T) {
	svc := enrolService(t)
	_, certPEM := enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	old := parseCertPEM(t, certPEM)

	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)
	freshPEM, err := svc.ca.SignRenewal(old, csr)
	require.NoError(t, err)
	fresh := parseCertPEM(t, freshPEM)
	require.NotEqual(t, SPKIOf(old), SPKIOf(fresh), "a renewal with a new key")
	require.NoError(t, CheckNodeKey(svc.db.DB(), fresh), "the new key is admitted")
	require.NoError(t, CheckNodeKey(svc.db.DB(), old), "the old one is accepted for a short overlap")

	rec, err := loadNodeKeys(svc.db.DB(), "pi-04")
	require.NoError(t, err)
	require.Len(t, rec.Keys, 2)
	for _, k := range rec.Keys {
		if k.SPKI == SPKIOf(old) {
			assert.WithinDuration(t, old.NotAfter, k.Until, time.Second, "the old key lasts as long as its certificate")
		}
	}

	// The renewal never reached the node: it still has only the old certificate and asks again over it.
	again, err := svc.ca.SignRenewal(old, csr)
	require.NoError(t, err, "the old key still renews, however long ago the first renewal was")
	require.NoError(t, CheckNodeKey(svc.db.DB(), parseCertPEM(t, again)))
	require.NoError(t, CheckNodeKey(svc.db.DB(), old))

	// Someone holding only a copy of the root key cannot get a renewal for pi-04 either: its key is not the admitted one.
	forged := signedFor(t, svc, "pi-04", "10.0.0.4")
	_, err = svc.ca.SignRenewal(forged, csr)
	require.ErrorIs(t, err, ErrUnauthorized)
}

func TestRemovingANodeForgetsItsPin(t *testing.T) {
	svc := enrolService(t)
	enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)
	_, err := loadNodeKeys(svc.db.DB(), "pi-04")
	require.NoError(t, err)
	_, err = svc.RevokeNode("pi-04")
	require.NoError(t, err)
	_, err = loadNodeKeys(svc.db.DB(), "pi-04")
	require.ErrorIs(t, err, errNoPin)
}

func TestTheFirstNodePinsItsOwnKeyOnceAndOnlyOnce(t *testing.T) {
	svc := enrolService(t)
	own := signedFor(t, svc, "pi-01", "10.0.0.1")
	ownPEM := certPEMOf(own)
	require.NoError(t, PinOwnKey(svc.db.DB(), nil, ownPEM))
	require.NoError(t, CheckNodeKey(svc.db.DB(), own))
	other := signedFor(t, svc, "pi-01", "10.0.0.1")
	require.NoError(t, PinOwnKey(svc.db.DB(), nil, certPEMOf(other)), "a second call changes nothing")
	require.ErrorIs(t, CheckNodeKey(svc.db.DB(), other), replicated.ErrKeyNotAdmitted)
}

func certPEMOf(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func TestPinsCanOnlyBeRequiredOnceEveryMemberHasOne(t *testing.T) {
	svc := enrolService(t)
	enrolNode(t, svc, "pi-04", "10.0.0.4", "spencer", false)

	pinned, missing, required, err := PinStatus(svc.db.DB(), []string{"pi-04", "pi-05"})
	require.NoError(t, err)
	require.Len(t, pinned, 1)
	assert.Equal(t, "pi-04", pinned[0].ID)
	assert.Equal(t, "enrol", pinned[0].By, "how the pin was made is shown")
	rec, lerr := loadNodeKeys(svc.db.DB(), "pi-04")
	require.NoError(t, lerr)
	assert.Equal(t, shortFingerprint(rec.Keys[0].SPKI), pinned[0].Fingerprint)
	assert.Regexp(t, `^([0-9a-f]{2}:){7}[0-9a-f]{2}$`, pinned[0].Fingerprint, "eight bytes, written in pairs")
	assert.Equal(t, []string{"pi-05"}, missing)
	assert.False(t, required)

	err = RequirePins(svc.db.DB(), nil, []string{"pi-04", "pi-05"})
	require.ErrorIs(t, err, ErrPinsMissing)
	assert.Contains(t, err.Error(), "pi-05", "the member without a pin is named")
	_, _, required, err = PinStatus(svc.db.DB(), nil)
	require.NoError(t, err)
	assert.False(t, required, "nothing was turned on")

	require.NoError(t, RequirePins(svc.db.DB(), nil, []string{"pi-04"}))
	_, _, required, err = PinStatus(svc.db.DB(), nil)
	require.NoError(t, err)
	assert.True(t, required)
}
