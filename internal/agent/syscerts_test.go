package agent

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

type certOpts struct {
	rsaBits   int
	cn        string
	ca        bool
	notAfter  time.Time
	notBefore time.Time
	names     []string
}

func makeCert(t *testing.T, o certOpts) (*x509.Certificate, []byte) {
	t.Helper()
	var key crypto.Signer
	var pub crypto.PublicKey
	if o.rsaBits > 0 {
		k, err := rsa.GenerateKey(rand.Reader, o.rsaBits)
		require.NoError(t, err)
		key, pub = k, &k.PublicKey
	} else {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		key, pub = k, &k.PublicKey
	}
	if o.notAfter.IsZero() {
		o.notAfter = time.Now().Add(365 * 24 * time.Hour)
	}
	if o.notBefore.IsZero() {
		o.notBefore = time.Now().Add(-time.Hour)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: o.cn},
		NotBefore: o.notBefore, NotAfter: o.notAfter,
		BasicConstraintsValid: true, IsCA: o.ca, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomains: o.names,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, key)
	require.NoError(t, err)
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// certNode fakes update-ca-certificates: it rebuilds the combined list from a base certificate and the anchors.
func certNode(t *testing.T) (sysEnv, *[]string, *x509.Certificate) {
	t.Helper()
	e := fakeEnv(t, []string{"update-ca-certificates"}, nil)
	base, basePEM := makeCert(t, certOpts{cn: "Base Root", ca: true})
	writeFile(t, e.fs.root, "etc/ssl/certs/ca-certificates.crt", string(basePEM))
	var calls []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name != "update-ca-certificates" {
			return nil, os.ErrNotExist
		}
		out := basePEM
		ents, _ := os.ReadDir(filepath.Join(e.fs.root, "usr/local/share/ca-certificates"))
		for _, en := range ents {
			if b, err := os.ReadFile(filepath.Join(e.fs.root, "usr/local/share/ca-certificates", en.Name())); err == nil && !en.IsDir() {
				out = append(append([]byte{}, out...), b...)
			}
		}
		return nil, os.WriteFile(filepath.Join(e.fs.root, "etc/ssl/certs/ca-certificates.crt"), out, 0o644)
	}
	return e, &calls, base
}

func certReqAdd(pemText string, ack bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "certificate", CertAction: "add", CertPem: pemText, AckRisk: ack}
}

func certReqRemove(fp string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "certificate", CertAction: "remove", CertFingerprint: fp}
}

func TestTheViewListsAddedAuthoritiesAndWhatCannotBeRead(t *testing.T) {
	e, _, _ := certNode(t)
	_, hostile := makeCert(t, certOpts{cn: "Evil\nCA\u202e", ca: true})
	c1, p1 := makeCert(t, certOpts{cn: "Home CA", ca: true})
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/"+anchorFileName(certPrint(c1)), string(p1))
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/other.crt", string(hostile))
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/junk.crt", "not a certificate")
	require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(e.fs.root, "usr/local/share/ca-certificates/link.crt")))
	r := collectCertificates(context.Background(), e)
	require.True(t, r.Known)
	assert.Equal(t, "update-ca-certificates", r.Tool)
	assert.EqualValues(t, 1, r.BundleCount)
	by := map[string]*pb.CertAnchor{}
	for _, a := range r.Anchors {
		by[a.File] = a
	}
	require.Len(t, by, 4)
	home := by[anchorFileName(certPrint(c1))]
	assert.True(t, home.Ours)
	assert.True(t, home.IsCa)
	assert.Equal(t, certPrint(c1), home.Fingerprint)
	assert.Equal(t, "CN=Home CA", home.Subject)
	assert.False(t, by["other.crt"].Ours, "not added from here")
	assert.Equal(t, "CN=Evil CA", by["other.crt"].Subject, "control and direction characters are cleaned")
	assert.NotEmpty(t, by["junk.crt"].Problem)
	assert.Contains(t, by["link.crt"].Problem, "link")
}

func TestWithoutATrustToolTheAuthoritiesAreNotShownAndNothingChanges(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	r := collectCertificates(context.Background(), e)
	assert.False(t, r.Known)
	assert.NotEmpty(t, r.Warnings)
	_, pemText := makeCert(t, certOpts{cn: "X", ca: true})
	p, err := certChange{}.plan(context.Background(), e, certReqAdd(string(pemText), true))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refused)
}

func TestACertificateAuthorityIsAddedWithItsFingerprintShownAndRolledBackUnlessConfirmed(t *testing.T) {
	e, calls, _ := certNode(t)
	c1, pemText := makeCert(t, certOpts{cn: "Home CA", ca: true})
	p, err := certChange{}.plan(context.Background(), e, certReqAdd(string(pemText), false))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	all := strings.Join(p.Warnings, "\n")
	assert.Contains(t, all, colonPrint(certPrint(c1)), "the person sees the fingerprint to check")
	assert.Contains(t, all, "no name limits")
	assert.Contains(t, all, "tick the box")

	_, err = newChanges(t).apply(context.Background(), e, certReqAdd(string(pemText), false), 1)
	assert.Error(t, err, "no tick, no change")
	_, statErr := os.Stat(filepath.Join(e.fs.root, "usr/local/share/ca-certificates", anchorFileName(certPrint(c1))))
	assert.True(t, os.IsNotExist(statErr))

	req := certReqAdd(string(pemText), true)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, certChange{}.verify(context.Background(), e, req))
	b, err := os.ReadFile(filepath.Join(e.fs.root, "usr/local/share/ca-certificates", anchorFileName(certPrint(c1))))
	require.NoError(t, err)
	got, err := firstCert(b)
	require.NoError(t, err)
	assert.Equal(t, certPrint(c1), certPrint(got), "the file holds the certificate that was shown")
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, statErr = os.Stat(filepath.Join(e.fs.root, "usr/local/share/ca-certificates", anchorFileName(certPrint(c1))))
	assert.True(t, os.IsNotExist(statErr), "taken out again")
	prints, _ := bundlePrints(e, mustStore(t, e))
	assert.False(t, prints[certPrint(c1)], "the list was rebuilt without it, after the file went")
	assert.Equal(t, []string{"update-ca-certificates --fresh", "update-ca-certificates --fresh"}, *calls, "update, then the same update to undo it")
}

func mustStore(t *testing.T, e sysEnv) certStore {
	t.Helper()
	st, ok := certStoreFor(e)
	require.True(t, ok)
	return st
}

func TestCertificatesThatMustNotBeAddedAreRefused(t *testing.T) {
	e, _, base := certNode(t)
	_, notCA := makeCert(t, certOpts{cn: "Site", ca: false})
	_, expired := makeCert(t, certOpts{cn: "Old", ca: true, notBefore: time.Now().Add(-48 * time.Hour), notAfter: time.Now().Add(-24 * time.Hour)})
	_, weak := makeCert(t, certOpts{cn: "Weak", ca: true, rsaBits: 1024})
	_, future := makeCert(t, certOpts{cn: "Later", ca: true, notBefore: time.Now().Add(24 * time.Hour), notAfter: time.Now().Add(48 * time.Hour)})
	basePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: base.Raw})
	c1, ok1 := makeCert(t, certOpts{cn: "Home CA", ca: true})
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/mine.crt", string(ok1))
	for name, in := range map[string]string{
		"not a CA":                  string(notCA),
		"expired":                   string(expired),
		"not yet valid":             string(future),
		"a 1024-bit RSA key":        string(weak),
		"already in the list":       string(basePEM),
		"already in the anchor dir": string(ok1),
	} {
		p, err := certChange{}.plan(context.Background(), e, certReqAdd(in, true))
		require.NoError(t, err, name)
		assert.NotEmpty(t, p.Refused, name)
	}
	_ = c1
}

func TestAnythingButOneCertificateIsRejected(t *testing.T) {
	e, _, _ := certNode(t)
	_, a := makeCert(t, certOpts{cn: "A", ca: true})
	_, b := makeCert(t, certOpts{cn: "B", ca: true})
	keyType := "EC " + "PRIVATE" + " KEY" // built here so no key header appears in the source
	withKey := string(a) + string(pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: []byte("not a key")}))
	for name, in := range map[string]string{
		"two certificates":              string(a) + string(b),
		"a key beside it":               withKey,
		"text after it":                 string(a) + "rm -rf /\n",
		"nothing":                       "",
		"not PEM":                       "hello",
		"only a key":                    string(pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: []byte("x")})),
		"too large":                     strings.Repeat("A", maxCertPEM+1),
		"a certificate that is not one": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})),
	} {
		_, err := certChange{}.plan(context.Background(), e, certReqAdd(in, true))
		assert.Error(t, err, name)
	}
	for _, c := range []*pb.SystemChange{{Kind: "certificate", CertAction: "other"}, certReqRemove("nothex"), certReqRemove("")} {
		_, err := certChange{}.plan(context.Background(), e, c)
		assert.Error(t, err)
	}
}

func TestOnlyAuthoritiesAddedFromHereAreRemovedAndTheyComeBackOnRollBack(t *testing.T) {
	e, _, _ := certNode(t)
	mine, mineP := makeCert(t, certOpts{cn: "Mine", ca: true})
	theirs, theirsP := makeCert(t, certOpts{cn: "Theirs", ca: true})
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/"+anchorFileName(certPrint(mine)), string(mineP))
	writeFile(t, e.fs.root, "usr/local/share/ca-certificates/theirs.crt", string(theirsP))
	_, err := e.run(context.Background(), "update-ca-certificates", "--fresh")
	require.NoError(t, err)

	p, err := certChange{}.plan(context.Background(), e, certReqRemove(certPrint(theirs)))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not added from here")
	p, err = certChange{}.plan(context.Background(), e, certReqRemove(strings.Repeat("0", 64)))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refused)

	req := certReqRemove(colonPrint(certPrint(mine)))
	p, err = certChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, certChange{}.verify(context.Background(), e, req))
	_, statErr := os.Stat(filepath.Join(e.fs.root, "usr/local/share/ca-certificates/theirs.crt"))
	assert.NoError(t, statErr, "someone else's file is untouched")
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	prints, _ := bundlePrints(e, mustStore(t, e))
	assert.True(t, prints[certPrint(mine)], "put back and trusted again")
}

func TestAnRSAKeyOf2048BitsIsAccepted(t *testing.T) {
	e, _, _ := certNode(t)
	_, ok := makeCert(t, certOpts{cn: "RSA CA", ca: true, rsaBits: 2048})
	p, err := certChange{}.plan(context.Background(), e, certReqAdd(string(ok), true))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}
