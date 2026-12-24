package services

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	assert.Contains(t, st.Warning, "remembers it")

	_, err = svc.Inventory(context.Background(), true)
	require.NoError(t, err)
	st, err = svc.Status()
	require.NoError(t, err)
	assert.True(t, st.Pinned, "the certificate seen at the first connection is remembered")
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
