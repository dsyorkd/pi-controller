package agentcmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/catrust"
)

type fakeStore struct {
	added [][]byte
	err   error
}

func (f *fakeStore) Add(p []byte, _ func(...string) error) error {
	if f.err != nil {
		return f.err
	}
	f.added = append(f.added, p)
	return nil
}

func testRootPEM(t *testing.T) []byte { return makeRootPEM(t, true) }

// makeRootPEM makes a root; limited gives it critical name constraints like the roots the controller makes now.
func makeRootPEM(t *testing.T, limited bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test fleet root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	if limited {
		tpl.PermittedDNSDomainsCritical = true
		tpl.PermittedDNSDomains = []string{"home.arpa"}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// caServer answers the CA download like a controller: next is 404 unless replacing.
func caServer(t *testing.T, root []byte, replacing bool, currentStatus int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ca/certificate", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("which") == "next" {
			if replacing {
				_, _ = w.Write(root)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if currentStatus != http.StatusOK {
			w.WriteHeader(currentStatus)
			return
		}
		_, _ = w.Write(root)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newJoinTrust(srv *httptest.Server, out *bytes.Buffer, root bool, store trustStore, storeErr error) joinTrust {
	return joinTrust{
		out: out, client: srv.Client(), controller: srv.URL, base: srv.URL + "/api/v1", root: root,
		store: func() (trustStore, error) { return store, storeErr },
	}
}

func TestJoinTrustsTheFleetCAWhenRoot(t *testing.T) {
	rootPEM := testRootPEM(t)
	fp, err := catrust.Fingerprint(rootPEM)
	require.NoError(t, err)
	var out bytes.Buffer
	store := &fakeStore{}

	newJoinTrust(caServer(t, rootPEM, false, http.StatusOK), &out, true, store, nil).trustAfterJoin()

	require.Len(t, store.added, 1)
	assert.Equal(t, string(rootPEM), string(store.added[0]))
	assert.Contains(t, out.String(), "Trusted the fleet CA ("+fp+")")
	assert.Contains(t, out.String(), "--no-trust-ca")
}

func TestJoinWithoutRootSaysWhatToRunAndInstallsNothing(t *testing.T) {
	rootPEM := testRootPEM(t)
	fp, _ := catrust.Fingerprint(rootPEM)
	var out bytes.Buffer
	store := &fakeStore{}

	newJoinTrust(caServer(t, rootPEM, false, http.StatusOK), &out, false, store, nil).trustAfterJoin()

	assert.Empty(t, store.added)
	assert.Contains(t, out.String(), "sudo pi ca trust --controller")
	assert.Contains(t, out.String(), fp)
}

func TestJoinStandsAsideWhileTheRootIsBeingReplacedAndSaysNothingMore(t *testing.T) {
	rootPEM := testRootPEM(t)
	var out bytes.Buffer
	store := &fakeStore{}

	newJoinTrust(caServer(t, rootPEM, true, http.StatusOK), &out, true, store, nil).trustAfterJoin()

	assert.Empty(t, store.added, "neither root is trusted without the administrator's word")
	assert.Contains(t, out.String(), "being replaced")
	assert.NotContains(t, out.String(), "stolen")
	assert.NotContains(t, out.String(), "compromis")
}

func TestJoinWithNoCAYetIsQuiet(t *testing.T) {
	var out bytes.Buffer
	store := &fakeStore{}

	newJoinTrust(caServer(t, nil, false, http.StatusNotFound), &out, true, store, nil).trustAfterJoin()

	assert.Empty(t, store.added)
	assert.Empty(t, out.String())
}

func TestJoinKeepsGoingWhenTheTrustStoreFailsOrTheAnswerIsJunk(t *testing.T) {
	rootPEM := testRootPEM(t)
	var out bytes.Buffer
	newJoinTrust(caServer(t, rootPEM, false, http.StatusOK), &out, true, &fakeStore{err: errors.New("disk full")}, nil).trustAfterJoin()
	assert.Contains(t, out.String(), "Could not trust the fleet CA")
	assert.Contains(t, out.String(), "disk full")

	out.Reset()
	store := &fakeStore{}
	newJoinTrust(caServer(t, []byte("not a certificate"), false, http.StatusOK), &out, true, store, nil).trustAfterJoin()
	assert.Empty(t, store.added)
	assert.Contains(t, out.String(), "could not be read")
}

func TestJoinNeverTrustsOverPlainHTTPOrWhenSwitchedOff(t *testing.T) {
	var out bytes.Buffer
	srv := caServer(t, testRootPEM(t), false, http.StatusOK)

	maybeTrustCA(&out, srv.Client(), srv.URL, false, false) // httptest.NewServer is plain http
	assert.Contains(t, out.String(), "plain http")

	out.Reset()
	maybeTrustCA(&out, srv.Client(), "https://example.invalid", true, false)
	assert.Contains(t, out.String(), "plain http")

	out.Reset()
	maybeTrustCA(&out, srv.Client(), "https://example.invalid", false, true)
	assert.Empty(t, out.String(), "--no-trust-ca does nothing and says nothing")
}

func TestJoinDoesNotTrustARootWithoutNameLimitsByItself(t *testing.T) {
	rootPEM := makeRootPEM(t, false)
	fp, _ := catrust.Fingerprint(rootPEM)
	var out bytes.Buffer
	store := &fakeStore{}

	newJoinTrust(caServer(t, rootPEM, false, http.StatusOK), &out, true, store, nil).trustAfterJoin()

	assert.Empty(t, store.added, "a root that can sign for any name needs a person to check it")
	assert.Contains(t, out.String(), "sudo pi ca trust --controller")
	assert.Contains(t, out.String(), fp)
}

func TestNameLimitedNeedsCriticalConstraintsOnACA(t *testing.T) {
	ok, err := nameLimited(makeRootPEM(t, true))
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = nameLimited(makeRootPEM(t, false))
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = nameLimited([]byte("junk"))
	assert.Error(t, err)
}

func TestARootTheControllerMakesNowCountsAsLimited(t *testing.T) {
	root, err := ca.NewConstrained(t.TempDir(), "fleet", ca.DefaultConstraints())
	require.NoError(t, err)
	pemBytes, ok := root.Bytes("pem")
	require.True(t, ok)

	limited, err := nameLimited(pemBytes)
	require.NoError(t, err)
	assert.True(t, limited)
}
