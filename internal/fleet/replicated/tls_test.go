package replicated

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// nodeTLS issues a certificate for a node from authority and returns its TLS
// settings, trusting trust as the fleet CA.
func nodeTLS(t *testing.T, authority *ca.CA, trust []byte) *TLS {
	t.Helper()
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)
	certPEM, err := authority.Sign(csr, ca.SignOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{ca.NodeURI("node")}, Usage: ca.UsageBoth})
	require.NoError(t, err)
	keyPEM, err := ca.KeyPEM(key)
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return &TLS{CAPEM: trust, Cert: func() (*tls.Certificate, error) { return &pair, nil }}
}

func newTLSMember(t *testing.T, id, addr string, bootstrap bool, tc *TLS) *member {
	t.Helper()
	cfg := storage.DefaultConfig()
	dir := t.TempDir()
	cfg.Path = filepath.Join(dir, "pi.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	store := NewMultiStore(db.DB())
	n, err := Start(Config{ID: id, Addr: addr, DataDir: filepath.Join(dir, "raft"), Store: store, Bootstrap: bootstrap, Fast: true, TLS: tc})
	require.NoError(t, err)
	m := &member{id: id, addr: addr, dir: dir, db: db, node: n, store: store}
	t.Cleanup(func() { _ = m.node.Close() })
	return m
}

func TestNodesWithFleetCertificatesReplicateOverTLS(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()

	a := newTLSMember(t, "pi-03", addr(18700), true, nodeTLS(t, fleetCA, root))
	waitLeader(t, a)
	b := newTLSMember(t, "pi-04", addr(18701), false, nodeTLS(t, fleetCA, root))
	require.NoError(t, a.node.AddVoter(b.id, b.addr))

	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second))
	require.Eventually(t, func() bool { v, ok := b.setting("k"); return ok && v == "v" }, 5*time.Second, 50*time.Millisecond)
}

func TestANodeWithACertificateFromAnotherCAIsShutOut(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	rogueCA, err := ca.New(t.TempDir(), "someone else")
	require.NoError(t, err)

	a := newTLSMember(t, "pi-03", addr(18710), true, nodeTLS(t, fleetCA, fleetCA.CACertPEM()))
	waitLeader(t, a)
	rogue := newTLSMember(t, "rogue", addr(18711), false, nodeTLS(t, rogueCA, fleetCA.CACertPEM()))

	// The leader cannot talk to the rogue (a non-voter, so it cannot stall the leader), and
	// nothing the leader writes reaches it.
	_ = a.node.AddNonvoter(rogue.id, rogue.addr)
	assert.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "secret", Value: "x"}, 5*time.Second))
	time.Sleep(time.Second)
	_, ok := rogue.setting("secret")
	assert.False(t, ok, "a node the fleet CA did not sign receives nothing")
}

// intermediateTLS gives a node a certificate issued by a cluster-style
// intermediate CA that the fleet root signed, presented with its chain.
func intermediateTLS(t *testing.T, fleetCA *ca.CA) *TLS {
	t.Helper()
	icertPEM, ikeyPEM, err := fleetCA.IssueIntermediate("cluster", ca.IntermediateOptions{Domains: []string{"cluster.example"}})
	require.NoError(t, err)
	cb, _ := pem.Decode(icertPEM)
	icert, err := x509.ParseCertificate(cb.Bytes)
	require.NoError(t, err)
	kb, _ := pem.Decode(ikeyPEM)
	ikey, err := x509.ParseECPrivateKey(kb.Bytes)
	require.NoError(t, err)

	leafKey, err := ca.NewKey()
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		URIs:         []*url.URL{ca.NodeURI("mint")},
		Subject:      pkix.Name{CommonName: "mint"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, icert, &leafKey.PublicKey, ikey)
	require.NoError(t, err)
	pair := tls.Certificate{Certificate: [][]byte{der, icert.Raw}, PrivateKey: leafKey}
	return &TLS{CAPEM: fleetCA.CACertPEM(), Cert: func() (*tls.Certificate, error) { return &pair, nil }}
}

func TestACertificateFromAClusterIntermediateIsNotANodeIdentity(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	a := newTLSMember(t, "pi-03", addr(18740), true, nodeTLS(t, fleetCA, fleetCA.CACertPEM()))
	waitLeader(t, a)
	rogue := newTLSMember(t, "mint", addr(18741), false, intermediateTLS(t, fleetCA))

	_ = a.node.AddNonvoter(rogue.id, rogue.addr)
	assert.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "secret", Value: "x"}, 5*time.Second))
	time.Sleep(time.Second)
	_, ok := rogue.setting("secret")
	assert.False(t, ok, "a certificate minted by a cluster's CA is not accepted as a node")
}

func TestAFollowerForwardsItsWriteToTheLeader(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()

	var members []*member
	for i, boot := range []bool{true, false} {
		tc := nodeTLS(t, fleetCA, root)
		m := newTLSMember(t, "pi-0"+strconv.Itoa(i+3), addr(18720+i*10), boot, tc)
		fwd, ferr := ForwardAddr(m.addr)
		require.NoError(t, ferr)
		stop, ferr := m.node.ServeForward(fwd, tc)
		require.NoError(t, ferr)
		t.Cleanup(stop)
		if boot {
			waitLeader(t, m)
		} else {
			require.NoError(t, members[0].node.AddVoter(m.id, m.addr))
		}
		members = append(members, m)
	}
	leader, follower := members[0], members[1]
	require.Eventually(t, func() bool { return follower.node.Leader() == leader.addr }, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "from", Value: "follower"}, 5*time.Second))
	require.Eventually(t, func() bool { v, ok := leader.setting("from"); return ok && v == "follower" }, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { v, ok := follower.setting("from"); return ok && v == "follower" }, 5*time.Second, 50*time.Millisecond)

	// What a forwarded write changed can be read straight back on the follower,
	// with no waiting, because the call returns only once the follower has applied it.
	for i := 0; i < 40; i++ {
		key := "rb" + strconv.Itoa(i)
		require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: key, Value: "v"}, 5*time.Second))
		_, ok := follower.setting(key)
		require.True(t, ok, "write %d is visible on the follower as soon as the call returns", i)
	}

	// Errors the caller tells apart survive the trip.
	err = follower.node.ApplyOrForward(Command{Type: CmdTokenUse, Key: "nope", Now: time.Now().UTC()}, 5*time.Second)
	assert.ErrorIs(t, err, ErrTokenUnavailable)
}

func TestOnlyANodeIdentityIssuedByTheRootIsAccepted(t *testing.T) {
	withURI := &x509.Certificate{URIs: []*url.URL{ca.NodeURI("pi-03")}}
	plain := &x509.Certificate{}
	root, mid := &x509.Certificate{}, &x509.Certificate{}

	ok := tls.ConnectionState{PeerCertificates: []*x509.Certificate{withURI}, VerifiedChains: [][]*x509.Certificate{{withURI, root}}}
	assert.NoError(t, requireRootIssued(ok))

	viaIntermediate := tls.ConnectionState{PeerCertificates: []*x509.Certificate{withURI}, VerifiedChains: [][]*x509.Certificate{{withURI, mid, root}}}
	assert.Error(t, requireRootIssued(viaIntermediate), "an intermediate's certificate is not a node")

	notANode := tls.ConnectionState{PeerCertificates: []*x509.Certificate{plain}, VerifiedChains: [][]*x509.Certificate{{plain, root}}}
	assert.Error(t, requireRootIssued(notANode), "a root-signed service certificate is not a node")

	assert.Error(t, requireRootIssued(tls.ConnectionState{}))
}

func TestSilentConnectionsAreDroppedAndDoNotStopForwarding(t *testing.T) {
	old := handshakeTimeout
	handshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })

	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	var members []*member
	for i, boot := range []bool{true, false} {
		tc := nodeTLS(t, fleetCA, root)
		m := newTLSMember(t, "pi-0"+strconv.Itoa(i+3), addr(18780+i*10), boot, tc)
		fwd, ferr := ForwardAddr(m.addr)
		require.NoError(t, ferr)
		stop, ferr := m.node.ServeForward(fwd, tc)
		require.NoError(t, ferr)
		t.Cleanup(stop)
		if boot {
			waitLeader(t, m)
		} else {
			require.NoError(t, members[0].node.AddVoter(m.id, m.addr))
		}
		members = append(members, m)
	}
	leader, follower := members[0], members[1]
	require.Eventually(t, func() bool { return follower.node.Leader() == leader.addr }, 5*time.Second, 20*time.Millisecond)

	// A host opens a pile of connections to the forward port and says nothing.
	fwd, err := ForwardAddr(leader.addr)
	require.NoError(t, err)
	var silent []net.Conn
	for i := 0; i < maxHandshakes+50; i++ {
		c, derr := net.Dial("tcp", fwd)
		require.NoError(t, derr)
		silent = append(silent, c)
	}
	t.Cleanup(func() {
		for _, c := range silent {
			_ = c.Close()
		}
	})

	// The server hangs up on them rather than holding them forever...
	require.NoError(t, silent[0].SetReadDeadline(time.Now().Add(3*time.Second)))
	_, rerr := silent[0].Read(make([]byte, 1))
	assert.Error(t, rerr)
	var nerr net.Error
	assert.False(t, errors.As(rerr, &nerr) && nerr.Timeout(), "the server closed the connection; it did not just stay silent")

	// ...and a real peer still gets through.
	require.Eventually(t, func() bool {
		return follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second) == nil
	}, 10*time.Second, 100*time.Millisecond)
}
