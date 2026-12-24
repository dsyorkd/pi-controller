package replicated

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"time"
)

// CertSigner signs a renewed certificate for a node. peer is the certificate the
// node presented, so the new one can keep the same identity and addresses.
type CertSigner func(peer *x509.Certificate, csrPEM []byte) ([]byte, error)

// SetSigner lets this node answer renewal requests from other nodes. Every node
// that can sign (every serving node holds the fleet CA) should set it.
func (n *Node) SetSigner(s CertSigner) {
	n.signMu.Lock()
	n.signer = s
	n.signMu.Unlock()
}

func (n *Node) certSigner() CertSigner {
	n.signMu.Lock()
	defer n.signMu.Unlock()
	return n.signer
}

// handleRenewal signs a CSR for the node on the other end. Its identity is the
// certificate it presented, which the TLS layer already checked.
func (n *Node) handleRenewal(c net.Conn, csr string) {
	reply := forwardReply{Code: codeOther, Message: "renewal is not available on this node"}
	defer func() { _ = jsonEncode(c, reply) }()
	tc, ok := c.(*tls.Conn)
	if !ok || n.certSigner() == nil {
		return
	}
	peers := tc.ConnectionState().PeerCertificates
	if len(peers) == 0 {
		return
	}
	if !n.allowRequest(peers[0]) {
		reply = forwardReply{Code: codeRateLimited, Message: ErrTooManyRequests.Error()}
		return
	}
	cert, err := n.certSigner()(peers[0], []byte(csr))
	if err != nil {
		reply = forwardReply{Code: codeOther, Message: err.Error()}
		return
	}
	reply = forwardReply{Cert: string(cert)}
}

// RenewCertificate asks the leader to sign csrPEM for this node, and returns
// the new certificate. The leader sees who is asking from the certificate this
// node connects with, so a node can only renew itself.
func (n *Node) RenewCertificate(csrPEM []byte, timeout time.Duration) ([]byte, error) {
	return n.renewBy(csrPEM, time.Now().Add(timeout))
}

func (n *Node) renewBy(csrPEM []byte, deadline time.Time) ([]byte, error) {
	if n.forward.Load() == nil {
		return nil, errors.New("replicated: forwarding is not set up on this node")
	}
	leader := n.Leader()
	if leader == "" {
		return nil, errors.New("replicated: there is no leader to sign a certificate yet")
	}
	reply, err := n.exchangeBy(leader, forwardRequest{CSR: string(csrPEM)}, deadline)
	if err != nil {
		return nil, err
	}
	if err := reply.err(); err != nil {
		return nil, err
	}
	return []byte(reply.Cert), nil
}

// RenewCertificateFrom asks the leader to sign csrPEM, and when the leader
// cannot (it does not hold the fleet root key) or does not answer, asks each of
// the members named in holders in turn. A renewal can safely be asked of the next
// one even when an answer was lost: a second certificate for the same node does no
// harm. The first certificate wins; otherwise the errors are joined. timeout is
// the whole budget, not each try's.
func (n *Node) RenewCertificateFrom(holders []string, csrPEM []byte, timeout time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	cert, err := n.renewBy(csrPEM, deadline)
	if err == nil {
		return cert, nil
	}
	errs := []error{err}
	for _, id := range holders {
		addr, ok := n.addrOf(id)
		if !ok {
			continue
		}
		reply, xerr := n.exchangeBy(addr, forwardRequest{CSR: string(csrPEM)}, deadline)
		if xerr == nil {
			xerr = reply.err()
		}
		if xerr == nil {
			return []byte(reply.Cert), nil
		}
		errs = append(errs, xerr)
	}
	return nil, errors.Join(errs...)
}
