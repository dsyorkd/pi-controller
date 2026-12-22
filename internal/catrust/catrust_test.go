package catrust

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

func newCA(t *testing.T) *ca.CA {
	t.Helper()
	c, err := ca.New(t.TempDir(), "")
	require.NoError(t, err)
	return c
}

func TestFetchChecksFingerprint(t *testing.T) {
	c := newCA(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/ca/certificate", r.URL.Path)
		_, _ = w.Write(c.CACertPEM())
	}))
	defer srv.Close()

	got, err := Fetch(srv.URL, c.Fingerprint())
	require.NoError(t, err)
	assert.Equal(t, c.CACertPEM(), got)

	// lower case and no colons still match
	_, err = Fetch(srv.URL, "")
	assert.Error(t, err, "fingerprint is required")
	_, err = Fetch(srv.URL, "00:11")
	assert.ErrorContains(t, err, "mismatch")
}

func TestFetchRejectsNonCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer srv.Close()
	_, err := Fetch(srv.URL, "AA")
	assert.Error(t, err)
}

func TestInstallAndRemove(t *testing.T) {
	c := newCA(t)
	s := Store{Dir: filepath.Join(t.TempDir(), "certs"), Refresh: []string{"refresh", "now"}}
	var ran [][]string
	run := func(a ...string) error { ran = append(ran, a); return nil }

	require.NoError(t, s.Install(c.CACertPEM(), run))
	assert.True(t, s.Installed())
	b, err := os.ReadFile(filepath.Join(s.Dir, fileName))
	require.NoError(t, err)
	assert.Equal(t, c.CACertPEM(), b)
	assert.Equal(t, [][]string{{"refresh", "now"}}, ran)

	require.NoError(t, s.Remove(run))
	assert.False(t, s.Installed())
	require.NoError(t, s.Remove(run), "removing twice is fine")

	assert.Error(t, s.Install([]byte("junk"), run))
}

func TestNormalizeFingerprint(t *testing.T) {
	assert.Equal(t, "AB:CD:EF", NormalizeFingerprint("ab cd-ef"))
	assert.Equal(t, "AB:CD", NormalizeFingerprint("abcd"))
}
