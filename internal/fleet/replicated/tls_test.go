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
	"sync"
	"sync/atomic"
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
func nodeTLS(t *testing.T, authority *ca.CA, trust []byte, id string) *TLS {
	t.Helper()
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)
	certPEM, err := authority.Sign(csr, ca.SignOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{ca.NodeURI(id)}, Usage: ca.UsageBoth})
	require.NoError(t, err)
	keyPEM, err := ca.KeyPEM(key)
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return &TLS{CAPEM: trust, JoinVia: "pi-03", Cert: func() (*tls.Certificate, error) { return &pair, nil },
		Revoked: func(serial string) (bool, error) {
			if revokedLookupFails.Load() {
				return false, errors.New("the revoked list could not be read")
			}
			_, ok := revokedForTest.Load(serial)
			return ok, nil
		},
		Pinned: func(c *x509.Certificate) error {
			if pinLookupFails.Load() {
				return errors.New("the pinned keys could not be read")
			}
			if _, ok := notAdmittedForTest.Load(c.SerialNumber.Text(16)); ok {
				return ErrKeyNotAdmitted
			}
			return nil
		}}
}

// notAdmittedForTest holds the serials of certificates whose key the fleet did not admit for their node id.
var notAdmittedForTest sync.Map

// pinLookupFails makes every pin check fail to read, as a database error would.
var pinLookupFails atomic.Bool

// revokedForTest holds the serials the tests have revoked. Serials are unique
// per certificate, so tests do not affect each other.
var revokedForTest sync.Map

// revokedLookupFails makes every revoked check fail, as a database error would.
var revokedLookupFails atomic.Bool

func serialOf(t *testing.T, tc *TLS) string {
	t.Helper()
	c, err := tc.Cert()
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	require.NoError(t, err)
	return leaf.SerialNumber.Text(16)
}

func newTLSMember(t *testing.T, id, addr string, bootstrap bool, tc *TLS, opts ...func(*Config)) *member {
	t.Helper()
	cfg := storage.DefaultConfig()
	dir := t.TempDir()
	cfg.Path = filepath.Join(dir, "pi.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	store := NewMultiStore(db.DB())
	cfgNode := Config{ID: id, Addr: addr, DataDir: filepath.Join(dir, "raft"), Store: store, Bootstrap: bootstrap, Fast: true, TLS: tc}
	for _, o := range opts {
		o(&cfgNode)
	}
	n, err := Start(cfgNode)
	require.NoError(t, err)
	m := &member{id: id, addr: addr, dir: dir, db: db, node: n, store: store}
	t.Cleanup(func() { _ = m.node.Close() })
	return m
}

// serveForward starts the forwarding port for m, as a serving node does.
func serveForward(t *testing.T, m *member, tc *TLS) {
	t.Helper()
	fwd, err := ForwardAddr(m.addr)
	require.NoError(t, err)
	stop, err := m.node.ServeForward(fwd, tc)
	require.NoError(t, err)
	t.Cleanup(stop)
}

func TestNodesWithFleetCertificatesReplicateOverTLS(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()

	atc := nodeTLS(t, fleetCA, root, "pi-03")
	a := newTLSMember(t, "pi-03", addr(18790), true, atc)
	serveForward(t, a, atc)
	waitLeader(t, a)
	btc := nodeTLS(t, fleetCA, root, "pi-04")
	b := newTLSMember(t, "pi-04", addr(18800), false, btc)
	serveForward(t, b, btc)
	// AddVoter returns once b has caught up, so the next write has its majority.
	require.NoError(t, a.node.AddVoter(b.id, b.addr))
	a.peers, b.peers = []*member{a, b}, []*member{a, b}

	mustApply(t, a, Command{Type: CmdSetSetting, Key: "k", Value: "v"})
	require.Eventually(t, func() bool { v, ok := b.setting("k"); return ok && v == "v" }, 5*time.Second, 50*time.Millisecond)
}

// A node that cannot be reached must not get a vote: a one-node fleet would
// otherwise lose its leader the moment it was admitted.
func TestAVoterThatCannotBeReachedNeverGetsAVote(t *testing.T) {
	old := catchUpTimeout
	catchUpTimeout = time.Second
	t.Cleanup(func() { catchUpTimeout = old })

	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	atc := nodeTLS(t, fleetCA, root, "pi-03")
	a := newTLSMember(t, "pi-03", addr(18810), true, atc)
	serveForward(t, a, atc)
	waitLeader(t, a)

	err = a.node.AddVoter("pi-09", addr(18820)) // nothing listens there
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without a vote")
	assert.False(t, a.node.isVoter("pi-09"))
	assert.True(t, a.node.isMember("pi-09"), "it stays on as a non-voter")

	// the one-node fleet still has its leader and still takes writes
	assert.True(t, a.node.IsLeader())
	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second))

	assert.Error(t, a.node.AddVoter("x", "not-an-address"))
	assert.Error(t, a.node.AddVoter("x", ":18830"))
}

func TestANodeWithACertificateFromAnotherCAIsShutOut(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	rogueCA, err := ca.New(t.TempDir(), "someone else")
	require.NoError(t, err)

	a := newTLSMember(t, "pi-03", addr(18710), true, nodeTLS(t, fleetCA, fleetCA.CACertPEM(), "pi-03"))
	waitLeader(t, a)
	rogue := newTLSMember(t, "rogue", addr(18711), false, nodeTLS(t, rogueCA, fleetCA.CACertPEM(), "rogue"))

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
	a := newTLSMember(t, "pi-03", addr(18740), true, nodeTLS(t, fleetCA, fleetCA.CACertPEM(), "pi-03"))
	waitLeader(t, a)
	rogue := newTLSMember(t, "mint", addr(18741), false, intermediateTLS(t, fleetCA))

	_ = a.node.AddNonvoter(rogue.id, rogue.addr)
	assert.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "secret", Value: "x"}, 5*time.Second))
	time.Sleep(time.Second)
	_, ok := rogue.setting("secret")
	assert.False(t, ok, "a certificate minted by a cluster's CA is not accepted as a node")
}

// leaderAndFollower starts two members that forward writes over TLS and returns
// them once the follower knows the leader. base is the first of the ports used.
func leaderAndFollower(t *testing.T, base int) (leader, follower *member) {
	t.Helper()
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()

	var members []*member
	for i, boot := range []bool{true, false} {
		tc := nodeTLS(t, fleetCA, root, "pi-0"+strconv.Itoa(i+3))
		m := newTLSMember(t, "pi-0"+strconv.Itoa(i+3), addr(base+i*10), boot, tc)
		fwd, ferr := ForwardAddr(m.addr)
		require.NoError(t, ferr)
		stop, ferr := m.node.ServeForward(fwd, tc)
		require.NoError(t, ferr)
		t.Cleanup(stop)
		if boot {
			waitLeader(t, m)
		} else {
			addVoter(t, members, m)
		}
		members = append(members, m)
	}
	leader, follower = members[0], members[1]
	require.Eventually(t, func() bool { return follower.node.Leader() == leader.addr }, 5*time.Second, 20*time.Millisecond)
	return leader, follower
}

func TestAFollowerForwardsItsWriteToTheLeader(t *testing.T) {
	leader, follower := leaderAndFollower(t, 18720)
	var err error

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

	// Consuming a setting works once, and the second try's answer survives forwarding.
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "once", Value: "1"}, 5*time.Second))
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdConsumeSetting, Key: "once"}, 5*time.Second))
	assert.ErrorIs(t, follower.node.ApplyOrForward(Command{Type: CmdConsumeSetting, Key: "once"}, 5*time.Second), ErrSettingGone)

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
		tc := nodeTLS(t, fleetCA, root, "pi-0"+strconv.Itoa(i+3))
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

// pair makes a leader and a follower that forward writes, over ports from base.
func pair(t *testing.T, base int) (leader, follower *member, fleetCA *ca.CA) {
	t.Helper()
	var err error
	fleetCA, err = ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	var members []*member
	for i, boot := range []bool{true, false} {
		id := "pi-0" + strconv.Itoa(i+3)
		tc := nodeTLS(t, fleetCA, root, id)
		m := newTLSMember(t, id, addr(base+i*10), boot, tc)
		fwd, ferr := ForwardAddr(m.addr)
		require.NoError(t, ferr)
		stop, ferr := m.node.ServeForward(fwd, tc)
		require.NoError(t, ferr)
		t.Cleanup(stop)
		m.node.SetSigner(func(peer *x509.Certificate, csr []byte) ([]byte, error) {
			pid, ok := ca.NodeID(peer)
			if !ok {
				return nil, errors.New("not a node")
			}
			return fleetCA.Sign(csr, ca.SignOptions{IPs: peer.IPAddresses, URIs: []*url.URL{ca.NodeURI(pid)}, Usage: ca.UsageBoth})
		})
		if boot {
			waitLeader(t, m)
		} else {
			require.NoError(t, members[0].node.AddVoter(m.id, m.addr))
		}
		members = append(members, m)
	}
	leader, follower = members[0], members[1]
	require.Eventually(t, func() bool { return follower.node.Leader() == leader.addr }, 5*time.Second, 20*time.Millisecond)
	return leader, follower, fleetCA
}

func TestANodeRenewsItsCertificateThroughTheLeader(t *testing.T) {
	_, follower, _ := pair(t, 18760)
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-04")
	require.NoError(t, err)
	certPEM, err := follower.node.RenewCertificate(csr, 5*time.Second)
	require.NoError(t, err)
	blk, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(blk.Bytes)
	require.NoError(t, err)
	id, ok := ca.NodeID(cert)
	require.True(t, ok)
	assert.Equal(t, "pi-04", id, "the renewed certificate keeps the identity the node connected with")
}

func TestOnlyAdmittedNodesMayWriteThroughTheLeader(t *testing.T) {
	leader, follower, fleetCA := pair(t, 18800)

	// A node with a valid certificate that was never admitted gets nowhere.
	otc := nodeTLS(t, fleetCA, fleetCA.CACertPEM(), "pi-09")
	outsider := newTLSMember(t, "pi-09", addr(18820), false, otc)
	fwd, err := ForwardAddr(outsider.addr)
	require.NoError(t, err)
	stop, err := outsider.node.ServeForward(fwd, otc)
	require.NoError(t, err)
	t.Cleanup(stop)
	_, err = outsider.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "planted", Value: "x"}}, 5*time.Second)
	assert.Error(t, err)
	_, ok := leader.setting("planted")
	assert.False(t, ok, "an unadmitted node cannot write")

	// The state of the whole fleet cannot be replaced from a follower.
	err = follower.node.ApplyOrForward(Command{Type: CmdImport, Value: "{}"}, 5*time.Second)
	assert.Error(t, err)

	// Removing a node takes its write access away, though its certificate is still valid.
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "before", Value: "1"}, 5*time.Second))
	require.NoError(t, leader.node.RemoveServer(follower.id))
	require.Eventually(t, func() bool {
		_, e := follower.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "after", Value: "1"}}, 5*time.Second)
		return e != nil
	}, 10*time.Second, 100*time.Millisecond, "a removed node can no longer write")
	_, ok = leader.setting("after")
	assert.False(t, ok)
}

func TestAJoiningNodeTalksOnlyToTheNodeThatAdmitsIt(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	joiner := newTLSMember(t, "pi-04", addr(18830), false, nodeTLS(t, fleetCA, root, "pi-04"))

	// Another holder of a valid fleet certificate is turned away before it is admitted.
	other := nodeTLS(t, fleetCA, root, "pi-09")
	pool, err := other.pool()
	require.NoError(t, err)
	c, err := tls.Dial("tcp", joiner.addr, other.clientConfig(pool, "127.0.0.1", joiner.addr))
	if err == nil {
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("x"))
		_, err = c.Read(make([]byte, 1))
	}
	assert.Error(t, err, "a certificate that is not the admitting node's is refused")

	// The node named to admit it gets through.
	leaderTLS := nodeTLS(t, fleetCA, root, "pi-03")
	pool, err = leaderTLS.pool()
	require.NoError(t, err)
	c2, err := tls.Dial("tcp", joiner.addr, leaderTLS.clientConfig(pool, "127.0.0.1", joiner.addr))
	require.NoError(t, err)
	defer c2.Close()
	_ = c2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, rerr := c2.Read(make([]byte, 1))
	var nerr net.Error
	assert.True(t, errors.As(rerr, &nerr) && nerr.Timeout(), "the admitting node's connection stays open: %v", rerr)
}

// A revoked certificate is refused even though the fleet CA signed it and the
// node is still in the group, both for new writes and on a connection that was
// already open.
func TestARevokedCertificateIsRefusedNewAndOpenConnections(t *testing.T) {
	old := recheckEvery
	recheckEvery = 200 * time.Millisecond
	t.Cleanup(func() { recheckEvery = old })
	leader, follower, _ := pair(t, 18830)
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "before", Value: "1"}, 5*time.Second))

	// An open Raft connection from the follower, made the way a peer would.
	ftc := follower.node.forward.Load().tls
	pool, err := ftc.pool()
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(leader.addr)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", leader.addr, ftc.clientConfig(pool, host, leader.addr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	revokedForTest.Store(serialOf(t, ftc), true)

	require.Eventually(t, func() bool {
		_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_, rerr := conn.Read(make([]byte, 1))
		var ne net.Error
		return rerr != nil && !(errors.As(rerr, &ne) && ne.Timeout())
	}, 10*time.Second, 100*time.Millisecond, "the open connection is closed")

	_, err = follower.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "after", Value: "1"}}, 5*time.Second)
	assert.Error(t, err, "it cannot write any more")
	_, ok := leader.setting("after")
	assert.False(t, ok)
}

// A node must not talk to a server whose certificate has been revoked either.
func TestANodeDoesNotDialAPeerWithARevokedCertificate(t *testing.T) {
	leader, follower, _ := pair(t, 19150)
	_, err := follower.node.exchange(leader.addr, forwardRequest{Status: true}, 5*time.Second)
	require.NoError(t, err, "it works before the revocation")

	revokedForTest.Store(serialOf(t, leader.node.forward.Load().tls), true)
	_, err = follower.node.exchange(leader.addr, forwardRequest{Status: true}, 5*time.Second)
	assert.Error(t, err)
}

// When the revoked list cannot be read, a new connection or write is refused,
// but a connection that is already open is kept: one failed read must not cut
// the links between the members.
func TestAFailedRevokedLookupRefusesNewConnectionsButKeepsOpenOnes(t *testing.T) {
	old := recheckEvery
	recheckEvery = 150 * time.Millisecond
	t.Cleanup(func() { recheckEvery = old })
	leader, follower, _ := pair(t, 18870)

	ftc := follower.node.forward.Load().tls
	pool, err := ftc.pool()
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(leader.addr)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", leader.addr, ftc.clientConfig(pool, host, leader.addr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	time.Sleep(300 * time.Millisecond) // in TLS 1.3 the server finishes checking us after Dial returns
	revokedLookupFails.Store(true)
	t.Cleanup(func() { revokedLookupFails.Store(false) })
	_, err = follower.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "x", Value: "1"}}, 3*time.Second)
	assert.Error(t, err, "a new write is refused")

	time.Sleep(10 * recheckEvery)
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, rerr := conn.Read(make([]byte, 1))
	var ne net.Error
	assert.True(t, errors.As(rerr, &ne) && ne.Timeout(), "the open connection is still there: %v", rerr)
}

// A member's certificate names its node id, and the group knows which id lives at
// which address. A server that answers at a member's address with another
// member's identity is refused, even though its certificate is valid.
func TestADialedServerMustBeTheMemberThatLivesAtThatAddress(t *testing.T) {
	leader, follower, fleetCA := pair(t, 18890)
	impostor := nodeTLS(t, fleetCA, fleetCA.CACertPEM(), "pi-09") // a valid fleet certificate, for another id
	ipool, err := impostor.pool()
	require.NoError(t, err)
	spare := addr(18920)
	ln, err := tls.Listen("tcp", spare, impostor.serverConfig(ipool, func(string) bool { return true }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); time.Sleep(time.Second); _ = c.Close() }()
		}
	}()

	// The group says pi-07 lives at the spare address.
	require.NoError(t, leader.node.AddNonvoter("pi-07", spare))
	require.Eventually(t, func() bool { id, ok := follower.node.idAt(spare); return ok && id == "pi-07" },
		10*time.Second, 50*time.Millisecond)

	ftc := follower.node.forward.Load().tls
	pool, err := ftc.pool()
	require.NoError(t, err)
	_, err = tls.Dial("tcp", spare, ftc.clientConfig(pool, "127.0.0.1", spare))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "belongs to", "pi-09's identity answered at pi-07's address")

	c, err := tls.Dial("tcp", leader.addr, ftc.clientConfig(pool, "127.0.0.1", leader.addr))
	require.NoError(t, err, "the member that lives at its own address is accepted")
	_ = c.Close()
}

func TestTheLeaderCanRefuseAForwardedWrite(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	var members []*member
	for i, boot := range []bool{true, false} {
		tc := nodeTLS(t, fleetCA, root, "pi-0"+strconv.Itoa(i+3))
		m := newTLSMember(t, "pi-0"+strconv.Itoa(i+3), addr(18760+i*10), boot, tc)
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

	var sawPeer string
	leader.node.SetForwardGuard(func(peer string, cmd Command) error {
		sawPeer = peer
		if cmd.Key == "guarded" {
			return errors.New("not for you")
		}
		return nil
	})
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "open", Value: "1"}, 5*time.Second))
	assert.Equal(t, "pi-04", sawPeer, "the guard is told who sent it, from the certificate")
	for _, typ := range []string{CmdSetSetting, CmdDeleteSetting, CmdConsumeSetting, CmdClaimSetting} {
		err := follower.node.ApplyOrForward(Command{Type: typ, Key: "guarded", Value: "o|1000|n"}, 5*time.Second)
		require.Error(t, err, typ)
		assert.Contains(t, err.Error(), "not for you", typ)
	}
	_, ok := leader.setting("guarded")
	assert.False(t, ok)
}

func TestAMemberCanAskAnotherMemberToDoSomethingOnlyItCan(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	var members []*member
	for i, boot := range []bool{true, false} {
		tc := nodeTLS(t, fleetCA, root, "pi-0"+strconv.Itoa(i+3))
		m := newTLSMember(t, "pi-0"+strconv.Itoa(i+3), addr(18790+i*10), boot, tc)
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
	a, b := members[0], members[1]
	require.Eventually(t, func() bool { return b.node.Leader() == a.addr }, 5*time.Second, 20*time.Millisecond)

	_, err = b.node.CallNode("pi-03", "echo", []byte("hi"), 5*time.Second)
	assert.Error(t, err, "a node with no handler answers nothing")

	var asker string
	a.node.SetOpHandler(func(op string, peer *x509.Certificate, payload []byte) ([]byte, error) {
		asker, _ = ca.NodeID(peer)
		if op == "refuse" {
			return nil, &OpError{Kind: "unauthorized", Message: "no"}
		}
		return append([]byte(op+":"), payload...), nil
	})
	out, err := b.node.CallNode("pi-03", "echo", []byte("hi"), 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "echo:hi", string(out))
	assert.Equal(t, "pi-04", asker, "the handler is told who asked, from the certificate")

	_, err = b.node.CallNode("pi-03", "refuse", nil, 5*time.Second)
	var oe *OpError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, "unauthorized", oe.Kind, "the kind of the refusal survives the trip")

	_, err = b.node.CallNode("pi-99", "echo", nil, time.Second)
	assert.Error(t, err, "a node that is not a member is not asked")
}

// When the leader holds no root key it cannot renew; the node asks a holder.
func TestRenewalFallsBackToAHolderWhenTheLeaderIsNotOne(t *testing.T) {
	leader, follower, _ := pair(t, 18820)
	leader.node.SetSigner(func(*x509.Certificate, []byte) ([]byte, error) {
		return nil, errors.New("this node does not hold the fleet's root key")
	})
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)

	_, err = follower.node.RenewCertificate(csr, 5*time.Second)
	require.Error(t, err)
	// The follower's own signer works, and it is the holder: ask it (itself).
	cert, err := follower.node.RenewCertificateFrom([]string{follower.id}, csr, 5*time.Second)
	require.NoError(t, err)
	assert.NotEmpty(t, cert)
	_, err = follower.node.RenewCertificateFrom([]string{"pi-99"}, csr, 2*time.Second)
	assert.Error(t, err, "a holder that is not a member is skipped, and the errors are reported")
}

// A member cannot hammer a holder: requests are limited per member, for requests
// to a holder and for renewals alike.
func TestAMemberIsLimitedInHowOftenItCanAskAHolder(t *testing.T) {
	leader, follower, _ := pair(t, 19200)
	leader.node.SetOpHandler(func(op string, _ *x509.Certificate, payload []byte) ([]byte, error) { return payload, nil })
	var got error
	for i := 0; i < requestBurst+3; i++ {
		_, got = follower.node.CallNode("pi-03", "echo", []byte("x"), 5*time.Second)
		if got != nil {
			assert.GreaterOrEqual(t, i, requestBurst, "the burst is allowed first")
			break
		}
	}
	require.ErrorIs(t, got, ErrTooManyRequests)
	assert.Contains(t, got.Error(), "too many requests")

	// Renewals draw on the same allowance.
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)
	_, err = follower.node.RenewCertificate(csr, 5*time.Second)
	assert.ErrorIs(t, err, ErrTooManyRequests)
}

// A node that has been taken out of the fleet can neither renew through a holder
// nor ask one to enrol a node.
func TestARemovedNodeCannotRenewOrAskAHolderToEnrol(t *testing.T) {
	leader, follower, _ := pair(t, 19230)
	leader.node.SetOpHandler(func(op string, _ *x509.Certificate, payload []byte) ([]byte, error) { return payload, nil })
	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "node")
	require.NoError(t, err)

	_, err = follower.node.CallNode("pi-03", "echo", []byte("x"), 5*time.Second)
	require.NoError(t, err, "a member is answered")
	_, err = follower.node.RenewCertificateFrom([]string{"pi-03"}, csr, 5*time.Second)
	require.NoError(t, err)

	require.NoError(t, leader.node.RemoveServer(follower.id))
	require.Eventually(t, func() bool {
		_, err := follower.node.CallNode("pi-03", "echo", []byte("x"), 2*time.Second)
		return err != nil
	}, 5*time.Second, 100*time.Millisecond, "a removed node is refused")
	_, err = follower.node.RenewCertificateFrom([]string{"pi-03"}, csr, 3*time.Second)
	assert.Error(t, err, "and cannot renew, from the leader or from a holder")
}

// A peer dialled by a bare host name fails with a message that says what to use.
func TestDialingByABareHostNameSaysWhatToUseInstead(t *testing.T) {
	root, err := ca.NewConstrained(t.TempDir(), "", ca.DefaultConstraints())
	require.NoError(t, err)
	server := nodeTLS(t, root, root.CACertPEM(), "pi-03")
	cert, err := server.Cert()
	require.NoError(t, err)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS13})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = c.Read(make([]byte, 1)); _ = c.Close() }()
		}
	}()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(root.CACertPEM()))
	client := nodeTLS(t, root, root.CACertPEM(), "pi-04")
	addr := ln.Addr().String()

	_, err = dialTLS(&net.Dialer{Timeout: 2 * time.Second}, addr, "pi-03", client.clientConfig(pool, "pi-03", addr))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "use the node's IP address or a name such as pi-03.local")

	c, err := dialTLS(&net.Dialer{Timeout: 2 * time.Second}, addr, "127.0.0.1", client.clientConfig(pool, "127.0.0.1", addr))
	require.NoError(t, err, "by IP address it connects")
	_ = c.Close()
}

// A certificate for a member's id whose key was not admitted is refused on new connections and cuts open ones, even
// though the fleet's root signed it. When the pins cannot be read, only new connections are refused.
func TestACertificateWithAKeyThatWasNotAdmittedIsRefusedButAnUnreadablePinKeepsOpenConnections(t *testing.T) {
	old := recheckEvery
	recheckEvery = 150 * time.Millisecond
	t.Cleanup(func() { recheckEvery = old })
	leader, follower, _ := pair(t, 18960)
	ftc := follower.node.forward.Load().tls
	pool, err := ftc.pool()
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(leader.addr)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", leader.addr, ftc.clientConfig(pool, host, leader.addr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	time.Sleep(300 * time.Millisecond)

	pinLookupFails.Store(true)
	t.Cleanup(func() { pinLookupFails.Store(false) })
	_, err = follower.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "x", Value: "1"}}, 3*time.Second)
	assert.Error(t, err, "a new write is refused while the pins cannot be read")
	time.Sleep(10 * recheckEvery)
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, rerr := conn.Read(make([]byte, 1))
	var ne net.Error
	assert.True(t, errors.As(rerr, &ne) && ne.Timeout(), "the open connection is kept: %v", rerr)
	pinLookupFails.Store(false)

	notAdmittedForTest.Store(serialOf(t, ftc), true)
	require.Eventually(t, func() bool {
		_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_, rerr := conn.Read(make([]byte, 1))
		return rerr != nil && !(errors.As(rerr, &ne) && ne.Timeout())
	}, 10*time.Second, 100*time.Millisecond, "the open connection is closed")
	_, err = follower.node.exchange(leader.addr, forwardRequest{Command: Command{Type: CmdSetSetting, Key: "y", Value: "1"}}, 3*time.Second)
	assert.Error(t, err, "the follower cannot write any more")
}
