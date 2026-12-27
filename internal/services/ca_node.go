package services

import (
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// NodeCertTTL is how long a node's fleet certificate lasts.
const NodeCertTTL = 365 * 24 * time.Hour

// NodeBundle is what a node needs to take part in the fleet's encrypted traffic:
// the CA it trusts and its own identity.
type NodeBundle struct {
	CAPEM       []byte
	CertPEM     []byte
	KeyPEM      []byte
	Fingerprint string
}

var (
	nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	hostPattern   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// ValidNodeID reports whether id is safe to use as a node identity: it goes into
// a certificate's identity URI, so only letters, digits, dot, dash and
// underscore, up to 63 characters.
func ValidNodeID(id string) bool { return nodeIDPattern.MatchString(id) }

// nodeHost checks an address (an IP or a host name, optionally with a port) and
// returns its host part for use as a certificate name.
func nodeHost(address string) (string, error) {
	host := address
	if h, port, err := net.SplitHostPort(address); err == nil {
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%w: %q has no valid port", ErrInvalidInput, address)
		}
		host = h
	}
	if net.ParseIP(host) != nil {
		return host, nil
	}
	if len(host) > 253 || !hostPattern.MatchString(host) {
		return "", fmt.Errorf("%w: %q is not an IP address or a host name", ErrInvalidInput, address)
	}
	return host, nil
}

// nodeSignOptions says what a node's certificate is for: its identity, and the
// address it is reached at when the root can sign it. A constrained root cannot
// sign a bare host name, so that is left out (the identity does not depend on it).
// An address outside the root's limits is refused, with a message that says what
// is allowed. Nothing is signed or spent here, so callers can ask before they
// use a token up.
func nodeSignOptions(root *ca.CA, id, host string, ttl time.Duration) (ca.SignOptions, error) {
	opts := ca.SignOptions{TTL: ttl, Usage: ca.UsageBoth, URIs: []*url.URL{ca.NodeURI(id)}}
	if ip := net.ParseIP(host); ip != nil {
		opts.IPs = []net.IP{ip}
	} else if root.Constraints().Limited() {
		opts.Names, _ = root.Constraints().Permitted([]string{host}, nil)
	} else {
		opts.Names = []string{host}
	}
	if err := root.Constraints().Check(opts.Names, opts.IPs); err != nil {
		return opts, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return opts, nil
}

// IssueNodeBundle makes a key and a node-identity certificate for the node
// called id, reached at address (an IP or a host name, with or without a port).
// Only the root signs these, so only a certificate from here is accepted as a
// node by the fleet's Raft transport.
func IssueNodeBundle(root *ca.CA, id, address string, ttl time.Duration) (*NodeBundle, error) {
	if !ValidNodeID(id) {
		return nil, fmt.Errorf("%w: a node id is letters, digits, dot, dash and underscore, up to 63 characters", ErrInvalidInput)
	}
	host, err := nodeHost(address)
	if err != nil {
		return nil, err
	}
	opts, err := nodeSignOptions(root, id, host, ttl)
	if err != nil {
		return nil, err
	}
	key, err := ca.NewKey()
	if err != nil {
		return nil, err
	}
	csr, err := ca.NewCSR(key, id)
	if err != nil {
		return nil, err
	}
	certPEM, err := root.Sign(csr, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	keyPEM, err := ca.KeyPEM(key)
	if err != nil {
		return nil, err
	}
	return &NodeBundle{CAPEM: root.CACertPEM(), CertPEM: certPEM, KeyPEM: keyPEM, Fingerprint: root.Fingerprint()}, nil
}

// SignRenewal signs a renewed certificate for the node that presented peer: same
// identity, same addresses, a fresh key and lifetime. The caller has already
// proved who it is by connecting with peer, so a node can only renew itself.
func (s *CAService) SignRenewal(peer *x509.Certificate, csrPEM []byte) ([]byte, error) {
	id, ok := ca.NodeID(peer)
	if !ok {
		return nil, fmt.Errorf("%w: the caller is not a fleet node", ErrInvalidInput)
	}
	root, err := s.Get()
	if err != nil {
		return nil, err
	}
	revoked, err := IsRevoked(s.db.DB(), SerialOf(peer))
	if err != nil {
		return nil, err // unknown counts as refused
	}
	if revoked {
		return nil, fmt.Errorf("%w: this certificate has been revoked", ErrUnauthorized)
	}
	if err := CheckNodeKey(s.db.DB(), peer); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	certPEM, err := root.Sign(csrPEM, ca.SignOptions{
		Names: peer.DNSNames, IPs: peer.IPAddresses, URIs: []*url.URL{ca.NodeURI(id)},
		TTL: NodeCertTTL, Usage: ca.UsageBoth,
	})
	if err != nil {
		return nil, err
	}
	addr := ""
	if len(peer.IPAddresses) > 0 {
		addr = peer.IPAddresses[0].String()
	} else if len(peer.DNSNames) > 0 {
		addr = peer.DNSNames[0]
	}
	if err := recordIssued(s.db.DB(), s.repl, certPEM, id, addr, "renewal"); err != nil {
		return nil, err
	}
	if err := moveNodeKey(s.db.DB(), s.repl, peer, certPEM, id); err != nil {
		return nil, err
	}
	return certPEM, nil
}
