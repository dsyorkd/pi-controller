package services

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnifi_ASelfSignedConsoleIsPinnedAtFirstUse(t *testing.T) {
	srv := fakeUnifi(t, "k", nil)
	svc, _ := newUnifiFixture(t)
	st, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true})
	require.NoError(t, err)
	assert.False(t, st.Pinned)
	assert.Contains(t, st.Warning, "trusted on first use")
	assert.Empty(t, st.Fingerprint)

	_, err = svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	st, err = svc.Status()
	require.NoError(t, err)
	assert.True(t, st.Pinned, "the certificate seen at the first connection is remembered")
	assert.Len(t, st.Fingerprint, 64, "and shown, so it can be compared with the console's own page")
	assert.Empty(t, st.Warning)

	// The same console keeps working.
	_, err = svc.Inventory(context.Background(), true)
	require.NoError(t, err)

	// A different certificate at the same address is refused, and the key is not sent.
	var keyShown bool
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyShown = r.Header.Get("X-API-KEY") != ""
	}))
	other.TLS = &tls.Config{Certificates: []tls.Certificate{freshCert(t)}} // httptest's own certificate is the same for every server
	other.StartTLS()
	defer other.Close()
	// Move the saved address to the other server without clearing the pin, as an
	// attacker answering at the old address would look to the client.
	require.NoError(t, svc.put(settingUnifiURL, other.URL))
	_, err = svc.Inventory(context.Background(), true)
	require.Error(t, err)
	assert.False(t, keyShown, "the API key never reached a console with another certificate")

	// Trusting a replaced certificate on purpose is explicit.
	require.NoError(t, svc.put(settingUnifiURL, srv.URL))
	_, err = svc.Save(UnifiSettings{URL: srv.URL, InsecureTLS: true, ForgetPin: true})
	require.NoError(t, err)
	st, _ = svc.Status()
	assert.False(t, st.Pinned)
}

func TestUnifi_ANewAddressNeedsTheKeyAgain(t *testing.T) {
	srv := fakeUnifi(t, "k", nil)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true})
	require.NoError(t, err)

	_, err = svc.Save(UnifiSettings{URL: "https://192.168.9.9", InsecureTLS: true})
	require.ErrorIs(t, err, ErrInvalidInput, "the saved key must not follow the address to another host")
	st, _ := svc.Status()
	assert.Equal(t, srv.URL, st.URL, "nothing was changed")

	st, err = svc.Save(UnifiSettings{URL: "https://192.168.9.9", APIKey: strp("new"), InsecureTLS: true})
	require.NoError(t, err)
	assert.Equal(t, "https://192.168.9.9", st.URL)

	// Saving the same address again without a key still keeps the key.
	_, err = svc.Save(UnifiSettings{URL: "192.168.9.9", InsecureTLS: true})
	require.NoError(t, err)
}

func TestUnifi_PlainHTTPIsWarnedAbout(t *testing.T) {
	svc, _ := newUnifiFixture(t)
	st, err := svc.Save(UnifiSettings{URL: "http://192.168.4.1", APIKey: strp("k")})
	require.NoError(t, err)
	assert.Contains(t, st.Warning, "plain http")
}

// freshCert makes a self-signed certificate that is not httptest's shared one.
func freshCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "other console"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: nil, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestUnifi_AFailedSaveOfThePinFailsTheConnection(t *testing.T) {
	srv := fakeUnifi(t, "k", nil)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true})
	require.NoError(t, err)
	// A store that refuses the pin, as a follower in a replicated fleet would.
	require.NoError(t, svc.db.DB().Exec(`CREATE TRIGGER no_pin BEFORE INSERT ON settings WHEN NEW.key = 'unifi.cert_pin' BEGIN SELECT RAISE(ABORT, 'read only'); END`).Error)

	_, err = svc.Inventory(context.Background(), true)
	require.Error(t, err, "an unremembered certificate is not trusted")
	assert.Contains(t, err.Error(), "could not save the console's certificate")
	st, _ := svc.Status()
	assert.False(t, st.Pinned)
}

func TestUnifi_ARefusedSaveLeavesThePinAlone(t *testing.T) {
	srv := fakeUnifi(t, "k", nil)
	svc, _ := newUnifiFixture(t)
	_, err := svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("k"), InsecureTLS: true})
	require.NoError(t, err)
	_, err = svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	before, _ := svc.Status()
	require.True(t, before.Pinned)

	// Each of these is refused after the point where the pin used to be dropped.
	_, err = svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp(""), InsecureTLS: true, ForgetPin: true})
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.Save(UnifiSettings{URL: srv.URL, APIKey: strp("bad\nkey"), InsecureTLS: false})
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.Save(UnifiSettings{URL: "https://192.168.9.9", APIKey: strp(""), InsecureTLS: true})
	require.ErrorIs(t, err, ErrInvalidInput)

	after, _ := svc.Status()
	assert.True(t, after.Pinned)
	assert.Equal(t, before.Fingerprint, after.Fingerprint)
}

func TestUnifi_RacingFirstConnectionsKeepOnePin(t *testing.T) {
	svc, _ := newUnifiFixture(t)
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		fp := fmt.Sprintf("%064x", i+1)
		go func() { results <- svc.rememberPin(fp) }()
	}
	var ok int
	for i := 0; i < 8; i++ {
		if <-results == nil {
			ok++
		}
	}
	assert.Equal(t, 1, ok, "only the first store wins; the rest are checked against it")
	pin, _, err := svc.get(settingUnifiPin)
	require.NoError(t, err)
	assert.NotEmpty(t, pin)
}
