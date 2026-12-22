package services

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

const (
	uiPendingKey = "ui.pending.key"
	uiPendingID  = "ui.pending.id"
)

const uiCertSyncEvery = 5 * time.Second

// UICertService gives this node's own web UI a certificate from the fleet CA.
// It is opt-in: an admin asks for the certificate, another admin action (or the
// same one) approves it, and from then on the UI serves it without a restart.
// Until then the configured certificate keeps being served.
type UICertService struct {
	ca  *CAService
	dns *DNSSDService
	dir string // <data_dir>/tls

	mu       sync.Mutex
	loaded   *tls.Certificate
	loadedAt time.Time // mtime of the cert file behind loaded
	lastSync time.Time
}

// NewUICertService creates the service. dns may be nil.
func NewUICertService(caSvc *CAService, dns *DNSSDService, dataDir string) *UICertService {
	return &UICertService{ca: caSvc, dns: dns, dir: filepath.Join(dataDir, "tls")}
}

func (s *UICertService) path(name string) string { return filepath.Join(s.dir, name) }

// UICertStatus says where the UI certificate stands.
type UICertStatus struct {
	State     string   `json:"state"` // none, pending, installed, denied
	RequestID string   `json:"request_id,omitempty"`
	Names     []string `json:"names,omitempty"`
	IPs       []string `json:"ips,omitempty"`
	NotAfter  string   `json:"not_after,omitempty"`
}

// defaultNames are the host names and addresses this node's UI is reached by.
func (s *UICertService) defaultNames() ([]string, []string, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return nil, nil, errors.New("cannot read this machine's host name")
	}
	if i := strings.IndexByte(host, '.'); i >= 0 {
		host = host[:i]
	}
	names := []string{host, "localhost"}
	if s.dns != nil {
		if d, derr := s.dns.Get(); derr == nil && d.Domain != "" {
			names = append(names, host+"."+d.Domain)
		}
	}
	ips := []string{"127.0.0.1"}
	if local, lerr := localIPv4(); lerr == nil {
		ips = append(ips, local...)
	}
	return names, ips, nil
}

func localIPv4() ([]string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out, nil
}

// Request makes a key for this node's UI and asks the CA to sign it.
func (s *UICertService) Request() (*ca.Request, error) {
	if _, err := s.ca.Get(); err != nil {
		return nil, err
	}
	names, ips, err := s.defaultNames()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	key, err := ca.NewKey()
	if err != nil {
		return nil, err
	}
	keyPEM, err := ca.KeyPEM(key)
	if err != nil {
		return nil, err
	}
	csr, err := ca.NewCSR(key, names[0])
	if err != nil {
		return nil, err
	}
	r, err := s.ca.Submit(csr, "Web UI of "+names[0], names, ips, ca.UsageServer)
	if err != nil {
		return nil, err
	}
	// The new key waits beside the request until its certificate is approved,
	// so the key being served never changes before the certificate does.
	if err := os.WriteFile(s.path(uiPendingKey), keyPEM, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(s.path(uiPendingID), []byte(r.ID), 0o600); err != nil {
		return nil, err
	}
	return r, nil
}

// Sync installs the certificate once its request is approved.
func (s *UICertService) Sync() (UICertStatus, error) {
	id, err := os.ReadFile(s.path(uiPendingID))
	if err != nil {
		return s.installedStatus(), nil
	}
	r, err := s.ca.Request(strings.TrimSpace(string(id)))
	if err != nil {
		return UICertStatus{State: "pending"}, err
	}
	st := UICertStatus{RequestID: r.ID, Names: r.Names, IPs: r.IPs}
	switch r.State {
	case ca.StateApproved:
		if err := s.install(r.Cert); err != nil {
			return st, err
		}
		return s.installedStatus(), nil
	case ca.StateDenied:
		_ = os.Remove(s.path(uiPendingID))
		_ = os.Remove(s.path(uiPendingKey))
		st.State = "denied"
	default:
		st.State = "pending"
	}
	return st, nil
}

func (s *UICertService) install(certPEM string) error {
	keyPEM, err := os.ReadFile(s.path(uiPendingKey))
	if err != nil {
		return err
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), keyPEM); err != nil {
		return fmt.Errorf("approved certificate does not match this node's key: %w", err)
	}
	// Key first: a reader that sees the new cert always finds a matching key.
	if err := os.WriteFile(s.path("ui.key"), keyPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(s.path("ui.crt"), []byte(certPEM), 0o644); err != nil { //nolint:gosec // a certificate is public
		return err
	}
	_ = os.Remove(s.path(uiPendingID))
	_ = os.Remove(s.path(uiPendingKey))
	return nil
}

func (s *UICertService) installedStatus() UICertStatus {
	c, err := s.load()
	if err != nil || c == nil {
		return UICertStatus{State: "none"}
	}
	return UICertStatus{State: "installed", Names: c.Leaf.DNSNames, NotAfter: c.Leaf.NotAfter.UTC().Format(time.RFC3339)}
}

func (s *UICertService) load() (*tls.Certificate, error) {
	st, err := os.Stat(s.path("ui.crt"))
	if err != nil {
		return nil, nil //nolint:nilerr // no installed certificate is not an error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded != nil && s.loadedAt.Equal(st.ModTime()) {
		return s.loaded, nil
	}
	pair, err := tls.LoadX509KeyPair(s.path("ui.crt"), s.path("ui.key"))
	if err != nil {
		return nil, err
	}
	leaf, err := x509Leaf(pair)
	if err != nil {
		return nil, err
	}
	pair.Leaf = leaf
	s.loaded, s.loadedAt = &pair, st.ModTime()
	return s.loaded, nil
}

// GetCertificate is for tls.Config: it serves the CA certificate once there is
// one, and the fallback (the configured certificate) until then. It also picks
// up an approval within a few seconds.
func (s *UICertService) GetCertificate(fallback func(*tls.ClientHelloInfo) (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		s.mu.Lock()
		due := time.Since(s.lastSync) > uiCertSyncEvery
		if due {
			s.lastSync = time.Now()
		}
		s.mu.Unlock()
		if due {
			_, _ = s.Sync()
		}
		if c, err := s.load(); err == nil && c != nil && time.Now().Before(c.Leaf.NotAfter) {
			return c, nil
		}
		if fallback != nil {
			return fallback(h)
		}
		return nil, errors.New("no certificate available")
	}
}

func x509Leaf(p tls.Certificate) (*x509.Certificate, error) {
	if len(p.Certificate) == 0 {
		return nil, errors.New("empty certificate")
	}
	return x509.ParseCertificate(p.Certificate[0])
}
