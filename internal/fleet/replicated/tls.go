package replicated

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// TLS makes the Raft transport mutually authenticated and encrypted. Every
// node presents a certificate signed by the fleet's CA, and refuses peers that
// do not.
type TLS struct {
	// CAPEM is the fleet CA certificate.
	CAPEM []byte
	// Cert returns this node's certificate. It is asked for on every
	// connection, so a renewed certificate takes effect without a restart.
	Cert func() (*tls.Certificate, error)

	// JoinVia is the id of the node that will admit this one. Until this node has
	// been given the group's membership it accepts Raft traffic from that node
	// only; once it has one, from members.
	JoinVia string

	// Revoked, when set, says whether a certificate (by its serial number in
	// hex) has been revoked. A revoked certificate is refused even though the
	// fleet CA signed it, on every new connection (in either direction) and on
	// connections already open. If it returns an error the answer is unknown: a
	// new connection or write is refused, and an open connection is kept (see
	// checkPeer), so one failed database read cannot cost the fleet its majority.
	Revoked func(serial string) (bool, error)

	// Pinned, when set, refuses a node certificate whose public key is not the one admitted for that node, whichever
	// root signed it. It is checked beside Revoked, with the same rule when it cannot be answered.
	Pinned func(c *x509.Certificate) error

	mu   sync.RWMutex
	node *Node
}

// bind ties the TLS settings to the node, so connections can be checked against
// the nodes the fleet has admitted.
func (t *TLS) bind(n *Node) {
	t.mu.Lock()
	t.node = n
	t.mu.Unlock()
}

func (t *TLS) bound() *Node {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.node
}

// checkRevoked refuses a revoked certificate. When the answer cannot be found it
// refuses unless failOpen is set.
func (t *TLS) checkRevoked(c *x509.Certificate, failOpen bool) error {
	if t.Revoked == nil {
		return nil
	}
	revoked, err := t.Revoked(c.SerialNumber.Text(16))
	switch {
	case err != nil && failOpen:
		return nil
	case err != nil:
		return errors.New("replicated: could not check whether the peer's certificate is revoked, so it is refused")
	case revoked:
		return errors.New("replicated: the peer's certificate has been revoked")
	}
	return nil
}

// checkPinned refuses a certificate whose key is not the admitted one. When the pin cannot be read, new connections
// fail closed and the recheck of open ones fails open, as for the revoked list.
func (t *TLS) checkPinned(c *x509.Certificate, failOpen bool) error {
	if t.Pinned == nil {
		return nil
	}
	err := t.Pinned(c)
	if err != nil && failOpen && !errors.Is(err, ErrKeyNotAdmitted) {
		return nil // the pin could not be read: keep the open connection
	}
	return err
}

// ErrKeyNotAdmitted is what a Pinned check answers when the certificate's key is definitely not the admitted one,
// as opposed to the pin being unreadable.
var ErrKeyNotAdmitted = errors.New("replicated: the peer's key was not admitted for its node id")

// allowedPeer is the one check a peer must pass: a node identity the fleet
// allows, with a certificate that has not been revoked.
func (t *TLS) allowedPeer(cs tls.ConnectionState, allow func(id string) bool) error {
	return t.checkPeer(cs, allow, false)
}

// checkPeer is allowedPeer with the choice of what to do when the revoked list
// cannot be read. New connections and writes fail closed. The recheck of open
// connections fails open: dropping the links to every peer because of one
// failed read could cost the fleet its majority, and a revoked node is still
// refused on its next connection and its next write.
func (t *TLS) checkPeer(cs tls.ConnectionState, allow func(id string) bool, failOpen bool) error {
	if err := requireRootIssued(cs); err != nil {
		return err
	}
	if err := t.checkRevoked(cs.PeerCertificates[0], failOpen); err != nil {
		return err
	}
	if err := t.checkPinned(cs.PeerCertificates[0], failOpen); err != nil {
		return err
	}
	id, _ := ca.NodeID(cs.PeerCertificates[0])
	if !allow(id) {
		return errors.New("replicated: the peer is not a member of this fleet")
	}
	return nil
}

// allowRaft decides who may speak Raft to this node. A node that has not been
// given the group's membership yet accepts only the node that is to admit it;
// once it has a membership, only nodes in it.
func (t *TLS) allowRaft(id string) bool {
	n := t.bound()
	if n == nil {
		return true
	}
	if n.joining() {
		return t.JoinVia != "" && id == t.JoinVia
	}
	return n.isMember(id)
}

// allowForward decides who may send writes: only admitted nodes.
func (t *TLS) allowForward(id string) bool {
	n := t.bound()
	return n != nil && n.isMember(id)
}

func (t *TLS) pool() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(t.CAPEM) {
		return nil, errors.New("replicated: the fleet CA certificate is not valid PEM")
	}
	return pool, nil
}

// requireRootIssued accepts only a peer that is a fleet node: its certificate
// was issued directly by the fleet root and carries a node identity. A
// certificate from an intermediate (such as a cluster's signing CA, whose key
// sits on that cluster's servers) also chains to the root, and an approved
// service certificate is signed by the root too, but neither is a node.
func requireRootIssued(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("replicated: the peer sent no certificate")
	}
	if _, ok := ca.NodeID(cs.PeerCertificates[0]); !ok {
		return errors.New("replicated: the peer's certificate is not a fleet node identity")
	}
	for _, chain := range cs.VerifiedChains {
		if len(chain) == 2 {
			return nil
		}
	}
	return errors.New("replicated: the peer's certificate was not issued directly by the fleet CA")
}

// serverConfig is used for peers that connect to this node.
func (t *TLS) serverConfig(pool *x509.CertPool, allow func(id string) bool) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error { return t.allowedPeer(cs, allow) },
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return t.Cert()
		},
	}
}

// clientConfig is used when this node connects to a peer; host is the peer's
// address, which its certificate must name.
//
// dialed is the address being connected to. A member's certificate names its
// node id, and the fleet knows which id lives at which address, so the server
// that answers must be that node: a certificate for another member, or one
// reachable at a recycled address, is refused. Where the address is not known
// to the group yet (a node still joining), only the address check applies.
func (t *TLS) clientConfig(pool *x509.CertPool, host, dialed string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    pool,
		ServerName: host,
		// The server we dial must not be a revoked node either.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if err := requireRootIssued(cs); err != nil {
				return err
			}
			if err := t.checkRevoked(cs.PeerCertificates[0], false); err != nil {
				return err
			}
			if err := t.checkPinned(cs.PeerCertificates[0], false); err != nil {
				return err
			}
			if n := t.bound(); n != nil {
				if want, ok := n.idAt(dialed); ok {
					if got, _ := ca.NodeID(cs.PeerCertificates[0]); got != want {
						return fmt.Errorf("replicated: the server at %s presented the identity of %q, but that address belongs to %q", dialed, got, want)
					}
				}
			}
			return nil
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return t.Cert()
		},
	}
}

// tlsLayer is a raft.StreamLayer that speaks TLS.
type tlsLayer struct {
	ln        net.Listener
	advertise net.Addr
	tls       *TLS
	pool      *x509.CertPool

	mu    sync.Mutex
	conns map[*trackedConn]struct{}
	stop  chan struct{}
	once  sync.Once
	every time.Duration // recheckEvery when the layer was made
}

func newTLSLayer(bind string, held net.Listener, advertise net.Addr, t *TLS) (*tlsLayer, error) {
	pool, err := t.pool()
	if err != nil {
		return nil, err
	}
	var ln *tlsListener
	if held != nil {
		ln = serveTLS(held, t.serverConfig(pool, t.allowRaft))
	} else {
		ln, err = listenTLS(bind, t.serverConfig(pool, t.allowRaft))
	}
	if err != nil {
		return nil, err
	}
	l := &tlsLayer{ln: ln, advertise: advertise, tls: t, pool: pool, stop: make(chan struct{}), every: recheckEvery}
	go l.watch()
	return l, nil
}

// Dial connects to a peer.
func (l *tlsLayer) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	host, _, err := net.SplitHostPort(string(addr))
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: timeout}
	return dialTLS(d, string(addr), host, l.tls.clientConfig(l.pool, host, string(addr)))
}

// recheckEvery is how often connections that are already open are checked again
// against the current membership and the revoked list. The handshake checks a
// peer once, and Raft keeps its connections open for a long time.
var recheckEvery = 5 * time.Second

// Accept waits for a peer. The connection is remembered so it can be closed if
// the peer is removed or its certificate is revoked later.
func (l *tlsLayer) Accept() (net.Conn, error) {
	c, err := l.ln.Accept()
	if err != nil {
		return nil, err
	}
	tc, ok := c.(*tls.Conn)
	if !ok {
		return c, nil
	}
	return l.track(tc), nil
}

// Close stops listening and drops the connections it is watching.
func (l *tlsLayer) Close() error {
	l.once.Do(func() { close(l.stop) })
	return l.ln.Close()
}

// trackedConn removes itself from the layer's list when it is closed.
type trackedConn struct {
	*tls.Conn
	layer *tlsLayer
}

func (c *trackedConn) Close() error {
	c.layer.mu.Lock()
	delete(c.layer.conns, c)
	c.layer.mu.Unlock()
	return c.Conn.Close()
}

func (l *tlsLayer) track(tc *tls.Conn) net.Conn {
	c := &trackedConn{Conn: tc, layer: l}
	l.mu.Lock()
	if l.conns == nil {
		l.conns = map[*trackedConn]struct{}{}
	}
	l.conns[c] = struct{}{}
	l.mu.Unlock()
	return c
}

// watch closes open connections whose peer no longer passes the checks.
func (l *tlsLayer) watch() {
	tick := time.NewTicker(l.every)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
		}
		l.mu.Lock()
		open := make([]*trackedConn, 0, len(l.conns))
		for c := range l.conns {
			open = append(open, c)
		}
		l.mu.Unlock()
		for _, c := range open {
			if l.tls.checkPeer(c.ConnectionState(), l.tls.allowRaft, true) != nil {
				_ = c.Close()
			}
		}
	}
}

// Addr is the address peers should use to reach this node.
func (l *tlsLayer) Addr() net.Addr { return l.advertise }

// dialTLS connects to a peer. A new root cannot sign a bare host name, so a peer
// that is dialled by one is refused for its name; say what to use instead of
// leaving the certificate error to be read.
func dialTLS(d *net.Dialer, addr, host string, cfg *tls.Config) (*tls.Conn, error) {
	c, err := tls.DialWithDialer(d, "tcp", addr, cfg)
	var he x509.HostnameError
	if err != nil && errors.As(err, &he) && net.ParseIP(host) == nil && !strings.Contains(host, ".") {
		return nil, fmt.Errorf("replicated: the certificate of %s does not cover the bare host name %q, which the fleet's root cannot sign: use the node's IP address or a name such as %s.local as its address (%w)", addr, host, host, err)
	}
	return c, err
}
