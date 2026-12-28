package handlers

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/enroll"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

func selfSigned(t *testing.T, dir string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ui"}, NotAfter: time.Now().Add(time.Hour)}, &x509.Certificate{}, &key.PublicKey, key)
	require.NoError(t, err)
	path := filepath.Join(dir, "ui.crt")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path
}

func TestInstallCommandPinsTheCertificateThatIsServed(t *testing.T) {
	file := selfSigned(t, t.TempDir())
	configured, err := enroll.PinFromFile(file)
	require.NoError(t, err)
	r := httptest.NewRequest("GET", "https://ctl.example/", nil)

	h := NewJoinHandler(nil, InstallOptions{PublicURL: "https://ctl.example", TLSCertFile: file}, logger.Default())
	cmd, _, err := h.installCommand(r, "pij_token", false)
	require.NoError(t, err)
	assert.Contains(t, cmd, configured, "the configured certificate is pinned while it is the one served")

	h = NewJoinHandler(nil, InstallOptions{PublicURL: "https://ctl.example", TLSCertFile: file, ServedPin: func() string { return "sha256//SERVED" }}, logger.Default())
	cmd, _, err = h.installCommand(r, "pij_token", false)
	require.NoError(t, err)
	assert.Contains(t, cmd, "sha256//SERVED", "the CA certificate's key is pinned once it is served")
	assert.NotContains(t, cmd, configured)
}

func TestInstallCommandWarnsWhenItBorrowsTheAddressFromTheRequest(t *testing.T) {
	r := httptest.NewRequest("GET", "https://ctl.example/", nil)

	unset := NewJoinHandler(nil, InstallOptions{}, logger.Default())
	cmd, warning, err := unset.installCommand(r, "pij_token", false)
	require.NoError(t, err)
	assert.Contains(t, cmd, "ctl.example")
	assert.Contains(t, warning, "api.public_url")

	set := NewJoinHandler(nil, InstallOptions{PublicURL: "https://ctl.example"}, logger.Default())
	_, warning, err = set.installCommand(r, "pij_token", false)
	require.NoError(t, err)
	assert.Empty(t, warning, "an address the admin set needs no warning")
}
