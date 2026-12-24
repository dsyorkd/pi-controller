package services

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/enroll"
)

func TestUICertSwapsAfterApproval(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)

	_, err := ui.Request()
	assert.True(t, IsNotFound(err), "needs a CA first")
	root, err := caSvc.Init("")
	require.NoError(t, err)

	st, err := ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "none", st.State)

	fallback := &tls.Certificate{Certificate: [][]byte{{1}}}
	get := ui.GetCertificate(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return fallback, nil })
	got, err := get(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	assert.Same(t, fallback, got, "configured certificate until approval")

	r, err := ui.Request()
	require.NoError(t, err)
	st, err = ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "pending", st.State)
	got, _ = get(&tls.ClientHelloInfo{})
	assert.Same(t, fallback, got, "still the old one while pending")

	_, err = caSvc.Approve(r.ID, "1", 24*time.Hour)
	require.NoError(t, err)
	st, err = ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "installed", st.State)
	assert.Contains(t, st.Names, "localhost")

	got, err = ui.load()
	require.NoError(t, err)
	require.NotNil(t, got)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root.CACertPEM())
	_, err = got.Leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "localhost"})
	assert.NoError(t, err, "signed by the fleet CA")
}

func TestUICertDenied(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)
	_, err := caSvc.Init("")
	require.NoError(t, err)
	r, err := ui.Request()
	require.NoError(t, err)
	_, err = caSvc.Deny(r.ID, "1", "no")
	require.NoError(t, err)
	st, err := ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "denied", st.State)
	st, _ = ui.Sync()
	assert.Equal(t, "none", st.State, "denial is cleaned up")
}

func TestTheUIKeyAndSoTheNodePinSurviveTheCAcertificate(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)
	_, err := caSvc.Init("")
	require.NoError(t, err)

	// The configured certificate's key, as the controller was started with.
	keyPEM, err := ca.KeyPEM(mustKey(t))
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "tls.key")
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
	ui.SetServingKey(keyFile)
	assert.Equal(t, "", ui.ServedPin(), "nothing served from the CA yet")

	r, err := ui.Request()
	require.NoError(t, err)
	_, err = caSvc.Approve(r.ID, "1", 24*time.Hour)
	require.NoError(t, err)
	_, err = ui.Sync()
	require.NoError(t, err)

	served, err := ui.load()
	require.NoError(t, err)
	require.NotNil(t, served)
	block, _ := pem.Decode(keyPEM)
	want, err := x509.ParseECPrivateKey(block.Bytes)
	require.NoError(t, err)
	wantPin := enroll.Pin(&x509.Certificate{RawSubjectPublicKeyInfo: mustSPKI(t, want)})
	assert.Equal(t, wantPin, ui.ServedPin(), "the CA certificate carries the configured key, so the pin is unchanged")
}

func TestServedPinIsEmptyAndStatusExpiredOnceTheCACertificateExpires(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)
	_, err := caSvc.Init("")
	require.NoError(t, err)
	r, err := ui.Request()
	require.NoError(t, err)
	_, err = caSvc.Approve(r.ID, "1", time.Hour)
	require.NoError(t, err)
	st, err := ui.Sync()
	require.NoError(t, err)
	require.Equal(t, "installed", st.State)
	assert.NotEmpty(t, ui.ServedPin())

	// Move the clock past expiry by rewriting the loaded certificate's end date.
	ui.mu.Lock()
	ui.loaded.Leaf.NotAfter = time.Now().Add(-time.Minute)
	ui.mu.Unlock()
	assert.Equal(t, "", ui.ServedPin(), "the configured certificate is what is served again")
	assert.Equal(t, "expired", ui.installedStatus().State, "and the status says so")
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ca.NewKey()
	require.NoError(t, err)
	return k
}

func mustSPKI(t *testing.T, k *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	require.NoError(t, err)
	return der
}

func TestARequestWarnsWhenTheConfiguredKeyCannotBeReused(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)
	_, err := caSvc.Init("")
	require.NoError(t, err)

	// An RSA key cannot be reused: requests use ECDSA keys.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	bad := filepath.Join(t.TempDir(), "tls.key")
	require.NoError(t, os.WriteFile(bad, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}), 0o600))
	ui.SetServingKey(bad)
	_, warning, err := ui.RequestWithNote()
	require.NoError(t, err)
	assert.Equal(t, UIKeyChangedWarning, warning)

	// A reusable key, or no configured key at all, gives no warning.
	keyPEM, err := ca.KeyPEM(mustKey(t))
	require.NoError(t, err)
	good := filepath.Join(t.TempDir(), "good.key")
	require.NoError(t, os.WriteFile(good, keyPEM, 0o600))
	ui.SetServingKey(good)
	_, warning, err = ui.RequestWithNote()
	require.NoError(t, err)
	assert.Empty(t, warning)
}
