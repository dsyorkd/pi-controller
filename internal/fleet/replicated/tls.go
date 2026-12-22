package replicated

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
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
func (t *TLS) serverConfig(pool *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: requireRootIssued,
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
	ln, err := tls.Listen("tcp", bind, t.serverConfig(pool))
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
