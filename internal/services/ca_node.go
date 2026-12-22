package services

import (
	"fmt"
	"net"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// NodeCertTTL is how long a node's fleet certificate lasts.
const NodeCertTTL = 365 * 24 * time.Hour

// NodeBundle is what a node needs to take part in the fleet's encrypted traffic:
// the CA it trusts and its own identity.
type NodeBundle struct {
	CAPEM       []byte `json:"ca"`
	CertPEM     []byte `json:"cert"`
	KeyPEM      []byte `json:"key"`
	Fingerprint string `json:"fingerprint"`
}

// IssueNodeBundle makes a key and a node-identity certificate for the node
// called id, reached at address (an IP or a host name, with or without a port).
// Only the root signs these, so only a certificate from here is accepted as a
// node by the fleet's Raft transport.
func IssueNodeBundle(root *ca.CA, id, address string, ttl time.Duration) (*NodeBundle, error) {
	if id == "" || address == "" {
		return nil, fmt.Errorf("%w: a node id and its address are required", ErrInvalidInput)
	}
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	opts := ca.SignOptions{TTL: ttl, Usage: ca.UsageBoth, URIs: nil}
	opts.URIs = append(opts.URIs, ca.NodeURI(id))
	if ip := net.ParseIP(host); ip != nil {
		opts.IPs = []net.IP{ip}
	} else {
		opts.Names = []string{host}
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

// IssueNode signs a node certificate with the fleet's CA, for an admin to hand
// to a node that is joining.
func (s *CAService) IssueNode(id, address string) (*NodeBundle, error) {
	root, err := s.Get()
	if err != nil {
		return nil, err
	}
	return IssueNodeBundle(root, id, address, NodeCertTTL)
}
