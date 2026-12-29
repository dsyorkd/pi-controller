//go:build e2e

package e2e

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With holder keys on, only chosen nodes can sign. The first node makes the root and holds it; the others serve the
// fleet but cannot open the root, and say which nodes can. An admin adds a second holder (the house node that must be
// able to sign while the lab is off, in the owner's words), and the first can then be switched off without the fleet
// losing the ability to issue certificates. Three real processes on 127.0.0.11-13.

type holderList struct {
	Holders    []string `json:"holders"`
	Warnings   []string `json:"warnings"`
	Candidates []struct {
		ID          string `json:"id"`
		Fingerprint string `json:"fingerprint"`
	} `json:"candidates"`
}

func (f *realFleet) holders(n *fleetNode) (holderList, int) {
	var out holderList
	code, raw := n.call(http.MethodGet, "/api/v1/fleet/ca/holders", f.tokenOf(n), nil)
	if code == http.StatusOK {
		require.NoError(f.t, json.Unmarshal(raw, &out), string(raw))
	}
	return out, code
}

// issue asks a node for a certificate for a service outside the fleet.
func (f *realFleet) issue(n *fleetNode, label string) (int, []byte) {
	return n.call(http.MethodPost, "/api/v1/ca/issue", f.tokenOf(n), map[string]any{"label": label, "names": []string{label + ".lab.home.arpa"}, "ttl_days": 30})
}

func TestOnlyHoldersSignAndASecondHolderKeepsTheFleetSigningWhenTheFirstIsGone(t *testing.T) {
	f := startRealFleetOpts(t, fleetOptions{holderKeys: true})
	a, b, c := f.nodes[0], f.nodes[1], f.nodes[2]

	// The first node holds the root alone, and the fleet says that is a risk.
	require.Eventually(t, func() bool {
		l, code := f.holders(a)
		return code == http.StatusOK && len(l.Candidates) == 2
	}, 90*time.Second, time.Second, "pi-b and pi-c publish a holder key\n%s", a.tail())
	l, _ := f.holders(a)
	assert.Equal(t, []string{"pi-a"}, l.Holders)
	assert.NotEmpty(t, l.Warnings, "one holder is a risk and the fleet says so")

	// A holder issues. The certificate chains to the fleet's public root, which every node serves.
	code, raw := f.issue(a, "grafana")
	require.Equal(t, http.StatusCreated, code, string(raw))
	var issued struct{ Cert string }
	require.NoError(t, json.Unmarshal(raw, &issued))
	root := f.publicRoot(c)
	assertChainsTo(t, issued.Cert, root, "grafana.lab.home.arpa")

	// A node that is not a holder cannot sign, and tells the admin where to go.
	f.assertRefusesAndNames(b, "proxmox", "holders: pi-a")

	// The admin adds pi-b, confirming the fingerprint pi-b shows for its own key.
	var fp string
	for _, cand := range l.Candidates {
		if cand.ID == "pi-b" {
			fp = cand.Fingerprint
		}
	}
	require.NotEmpty(t, fp)
	code, raw = a.call(http.MethodPost, "/api/v1/fleet/ca/holders", f.tokenOf(a), map[string]string{"id": "pi-b", "fingerprint": fp})
	require.Equal(t, http.StatusOK, code, string(raw))
	require.Eventually(t, func() bool {
		code, _ := f.issue(b, "proxmox")
		return code == http.StatusCreated
	}, 60*time.Second, time.Second, "pi-b signs once the root was sealed to it\n%s", b.tail())

	// The first holder goes away. Two of three members remain, so the fleet still has a leader and a holder.
	a.stop()
	require.Eventually(t, func() bool {
		code, raw := f.issue(b, "truenas")
		if code != http.StatusCreated {
			return false
		}
		var out struct{ Cert string }
		return json.Unmarshal(raw, &out) == nil && strings.Contains(out.Cert, "BEGIN CERTIFICATE")
	}, 120*time.Second, 2*time.Second, "pi-b still signs with pi-a gone\n%s", b.tail())

	// pi-c still cannot sign, and now names both holders.
	f.assertRefusesAndNames(c, "other", "pi-b")
}

// assertRefusesAndNames waits for a node that is not a holder to answer a request to sign with 409 and the holders. A
// node that is still catching up with the fleet answers 503 first, which says nothing about holders.
func (f *realFleet) assertRefusesAndNames(n *fleetNode, label, want string) {
	f.t.Helper()
	var code int
	var raw []byte
	require.Eventually(f.t, func() bool {
		code, raw = f.issue(n, label)
		return code != http.StatusServiceUnavailable && code != http.StatusUnauthorized
	}, 90*time.Second, time.Second, "%s answers\n%s", n.id, n.tail())
	assert.Equal(f.t, http.StatusConflict, code, string(raw))
	assert.Contains(f.t, string(raw), want)
}

// publicRoot reads the fleet's public root certificate from a node (no sign-in needed).
func (f *realFleet) publicRoot(n *fleetNode) *x509.CertPool {
	f.t.Helper()
	code, raw := n.call(http.MethodGet, "/api/v1/ca/certificate?format=pem", "", nil)
	require.Equal(f.t, http.StatusOK, code, string(raw))
	pool := x509.NewCertPool()
	require.True(f.t, pool.AppendCertsFromPEM(raw), "the root certificate")
	return pool
}

func assertChainsTo(t *testing.T, certPEM string, root *x509.CertPool, name string) {
	t.Helper()
	block, _ := pem.Decode([]byte(certPEM))
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	_, err = cert.Verify(x509.VerifyOptions{Roots: root, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err)
}
