package replicated

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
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
		MinVersion: tls.VersionTLS13,
		ClientCAs:  pool,
		ClientAuth: tls.RequireAndVerifyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if err := requireRootIssued(cs); err != nil {
				return err
			}
			id, _ := ca.NodeID(cs.PeerCertificates[0])
			if !allow(id) {
				return errors.New("replicated: the peer is not a member of this fleet")
			}
			return nil
		},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return t.Cert()
		},
	}
}

// clientConfig is used when this node connects to a peer; host is the peer's
// address, which its certificate must name.
func (t *TLS) clientConfig(pool *x509.CertPool, host string) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		RootCAs:          pool,
		ServerName:       host,
		VerifyConnection: requireRootIssued,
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
}

func newTLSLayer(bind string, advertise net.Addr, t *TLS) (*tlsLayer, error) {
	pool, err := t.pool()
	if err != nil {
		return nil, err
	}
	ln, err := listenTLS(bind, t.serverConfig(pool, t.allowRaft))
	if err != nil {
		return nil, err
	}
	return &tlsLayer{ln: ln, advertise: advertise, tls: t, pool: pool}, nil
}

// Dial connects to a peer.
func (l *tlsLayer) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	host, _, err := net.SplitHostPort(string(addr))
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: timeout}
	return tls.DialWithDialer(d, "tcp", string(addr), l.tls.clientConfig(l.pool, host))
}

// Accept waits for a peer.
func (l *tlsLayer) Accept() (net.Conn, error) { return l.ln.Accept() }

// Close stops listening.
func (l *tlsLayer) Close() error { return l.ln.Close() }

// Addr is the address peers should use to reach this node.
func (l *tlsLayer) Addr() net.Addr { return l.advertise }
