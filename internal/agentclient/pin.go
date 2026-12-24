package agentclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/dsyorkd/pi-controller/internal/catrust"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// PinStore remembers which certificate each node's agent must present. A node
// that has a pin is only ever reached over TLS with exactly that certificate,
// so it cannot be downgraded to plaintext or taken over by another machine on
// its address.
type PinStore interface {
	// Pin returns the SHA-256 fingerprint (lower-case hex) pinned for a node.
	Pin(nodeID uint) (string, bool)
	// SetPin records the pin for a node.
	SetPin(nodeID uint, fingerprint string) error
}

// MemPins is a PinStore that lives in memory. It is what a Client uses unless
// WithPins gives it a durable one.
type MemPins struct {
	mu sync.Mutex
	m  map[uint]string
}

// Pin implements PinStore.
func (p *MemPins) Pin(id uint) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fp, ok := p.m[id]
	return fp, ok
}

// SetPin implements PinStore.
func (p *MemPins) SetPin(id uint, fp string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[uint]string{}
	}
	p.m[id] = fp
	return nil
}

// WithPins stores agent certificate pins in p.
func WithPins(p PinStore) Option { return func(c *Client) { c.pins = p } }

// WithLegacy says which nodes were registered before agents served TLS and may
// still be reached in plaintext until they are upgraded. Without it no node is
// legacy, and a node whose agent does not speak TLS is simply unreachable.
func WithLegacy(f func(*models.Node) bool) Option { return func(c *Client) { c.legacy = f } }

// WithWarn sends the client's warnings (legacy plaintext agents, first-use
// pins) to f.
func WithWarn(f func(format string, args ...interface{})) Option {
	return func(c *Client) { c.warn = f }
}

// legacyRecheck (a variable so tests can shorten it) is how long a plaintext connection to an unpinned node is kept
// before the node is probed again, so that an agent that has been upgraded is
// noticed and pinned.
var legacyRecheck = time.Minute

// probeTimeout bounds the one TLS handshake used to learn an agent's pin.
const probeTimeout = 3 * time.Second

func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// pinnedCreds accepts only the certificate with fingerprint want.
func pinnedCreds(nodeID uint, want string) credentials.TransportCredentials {
	return credentials.NewTLS(catrust.UnverifiedTLS(func(leaf []byte) error {
		if _, err := x509.ParseCertificate(leaf); err != nil {
			return err
		}
		if fingerprint(leaf) != want {
			return fmt.Errorf("the agent on node %d presented a certificate that is not the one pinned for it (it was reinstalled, or another machine has its address): join the node again to pin the new certificate", nodeID)
		}
		return nil
	}))
}

// errNotTLS says the address answered, but not with TLS: an agent from before
// agents served TLS.
var errNotTLS = errors.New("the agent does not speak TLS")

// probe makes one TLS handshake with addr and returns the fingerprint of the
// certificate it presented. It fails with errNotTLS when the peer is up but is
// not a TLS server, and with the network error when it cannot be reached.
func probe(ctx context.Context, addr string) (string, error) {
	var fp string
	cfg := catrust.UnverifiedTLS(func(leaf []byte) error {
		fp = fingerprint(leaf)
		return nil
	})
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	d := &tls.Dialer{NetDialer: &net.Dialer{}, Config: cfg}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return "", err
		}
		var rh tls.RecordHeaderError
		if errors.As(err, &rh) || strings.Contains(err.Error(), "EOF") ||
			strings.Contains(err.Error(), "reset by peer") || strings.Contains(err.Error(), "first record") {
			return "", errNotTLS
		}
		return "", err
	}
	_ = conn.Close()
	if fp == "" {
		return "", errors.New("the agent presented no certificate")
	}
	return fp, nil
}
