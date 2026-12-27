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

func TestAddAndRemove(t *testing.T) {
	c := newCA(t)
	s := Store{Dir: filepath.Join(t.TempDir(), "certs"), Refresh: []string{"refresh", "now"}}
	var ran [][]string
	run := func(a ...string) error { ran = append(ran, a); return nil }

	require.NoError(t, s.Add(c.CACertPEM(), run))
	assert.True(t, s.Installed())
	b, err := os.ReadFile(filepath.Join(s.Dir, nameFor(c.Fingerprint())))
	require.NoError(t, err)
	assert.Equal(t, c.CACertPEM(), b)
	assert.Equal(t, [][]string{{"refresh", "now"}}, ran)

	require.NoError(t, s.Remove(run))
	assert.False(t, s.Installed())
	require.NoError(t, s.Remove(run), "removing twice is fine")

	assert.Error(t, s.Add([]byte("junk"), run))
}

func TestNormalizeFingerprint(t *testing.T) {
	assert.Equal(t, "AB:CD:EF", NormalizeFingerprint("ab cd-ef"))
	assert.Equal(t, "AB:CD", NormalizeFingerprint("abcd"))
}

// Only the first block of a bundle used to be checked against the fingerprint,
// and the whole body was then trusted. Nothing but the checked certificate may
// be returned or installed.
func TestABundleIsNeverTrustedBeyondItsFirstCertificate(t *testing.T) {
	good, rogue := newCA(t), newCA(t)
	bundle := append(append([]byte(nil), good.CACertPEM()...), rogue.CACertPEM()...)
	withTrailing := append(append([]byte(nil), good.CACertPEM()...), []byte("not a certificate\n")...)

	for name, body := range map[string][]byte{"two certificates": bundle, "trailing text": withTrailing} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
			defer srv.Close()
			_, err := Fetch(srv.URL, good.Fingerprint())
			assert.ErrorContains(t, err, "more than one certificate")

			s := Store{Dir: filepath.Join(t.TempDir(), "certs"), Refresh: []string{"refresh"}}
			assert.Error(t, s.Add(body, func(...string) error { return nil }))
			assert.False(t, s.Installed(), "nothing is written for a bundle")
		})
	}
}

func TestAddWritesTheParsedCertificateOnly(t *testing.T) {
	c := newCA(t)
	padded := append([]byte("\n\n"), c.CACertPEM()...)
	padded = append(padded, '\n', '\n')
	s := Store{Dir: filepath.Join(t.TempDir(), "certs"), Refresh: []string{"refresh"}}
	require.NoError(t, s.Add(padded, func(...string) error { return nil }))
	b, err := os.ReadFile(filepath.Join(s.Dir, nameFor(c.Fingerprint())))
	require.NoError(t, err)
	assert.Equal(t, c.CACertPEM(), b, "re-encoded, without the surrounding whitespace")
}

func TestTwoRootsAreTrustedTogetherAndOneIsRemovedByFingerprint(t *testing.T) {
	oldRoot, newRoot := newCA(t), newCA(t)
	s := Store{Dir: filepath.Join(t.TempDir(), "certs"), Refresh: []string{"refresh"}}
	run := func(...string) error { return nil }
	// What an older version wrote: one file for the old root.
	require.NoError(t, os.MkdirAll(s.Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(s.Dir, fileName), oldRoot.CACertPEM(), 0o644))
	// A certificate of someone else's in the same folder is never touched.
	other := filepath.Join(s.Dir, "company-ca.crt")
	require.NoError(t, os.WriteFile(other, newCA(t).CACertPEM(), 0o644))

	require.NoError(t, s.Add(newRoot.CACertPEM(), run))
	assert.True(t, s.Has(oldRoot.Fingerprint()), "adding the new root keeps the old one")
	assert.True(t, s.Has(newRoot.Fingerprint()))

	// Adding the old root again moves it to its own file and does not leave two copies.
	require.NoError(t, s.Add(oldRoot.CACertPEM(), run))
	_, err := os.Stat(filepath.Join(s.Dir, fileName))
	assert.True(t, os.IsNotExist(err), "the older single file is replaced by one named by fingerprint")
	assert.Len(t, s.ours(), 2)

	assert.ErrorContains(t, s.RemoveFingerprint("00:11:22", run), "no certificate with fingerprint", "a typo changes nothing")
	assert.True(t, s.Has(oldRoot.Fingerprint()))
	require.NoError(t, s.RemoveFingerprint(oldRoot.Fingerprint(), run))
	assert.False(t, s.Has(oldRoot.Fingerprint()))
	assert.True(t, s.Has(newRoot.Fingerprint()), "only the one asked for goes")
	_, err = os.Stat(other)
	assert.NoError(t, err, "a certificate this package did not add is left alone")

	require.NoError(t, s.Remove(run))
	assert.False(t, s.Installed())
	_, err = os.Stat(other)
	assert.NoError(t, err)
}

func TestFetchWhichAsksForTheRightRootAndRefusesOtherWords(t *testing.T) {
	c := newCA(t)
	var query string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write(c.CACertPEM())
	}))
	defer srv.Close()
	_, err := FetchWhich(srv.URL, c.Fingerprint(), "next")
	require.NoError(t, err)
	assert.Equal(t, "which=next", query)
	_, err = FetchWhich(srv.URL, c.Fingerprint(), "current")
	require.NoError(t, err)
	assert.Equal(t, "", query)
	_, err = FetchWhich(srv.URL, c.Fingerprint(), "../x")
	assert.ErrorContains(t, err, "--which must be")
}
