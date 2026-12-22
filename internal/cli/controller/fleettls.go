package controller

import (
	"crypto/tls"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/services"
)

const (
	tlsCAFile   = "ca.pem"
	tlsCertFile = "node.pem"
	tlsKeyFile  = "node.key"
)

func tlsDir(cfg *config.Config) string {
	if d := cfg.Fleet.Replication.TLSDir; d != "" {
		return d
	}
	return filepath.Join(cfg.App.DataDir, "raft-tls")
}

// fleetTLS returns the identity this node uses for Raft and forwarding. The
// first node creates the fleet CA and signs its own certificate. Every other
// node must already have been given one (POST /api/v1/fleet/invite): it cannot
// reach the others without it, and there is no way to trust a CA it fetched
// over the very connection it is trying to secure.
func fleetTLS(cfg *config.Config, id, advertise string) (*replicated.TLS, error) {
	dir := tlsDir(cfg)
	if !fileExists(filepath.Join(dir, tlsCertFile)) {
		if !cfg.Fleet.Replication.Bootstrap {
			return nil, fmt.Errorf("this node has no fleet identity in %s. Ask an admin of the fleet to enrol it "+
				"(POST /api/v1/fleet/invite with {\"id\": %q, \"address\": %q}) and save the answer's ca, cert and key there as %s, %s and %s",
				dir, id, advertise, tlsCAFile, tlsCertFile, tlsKeyFile)
		}
		if err := makeFirstIdentity(cfg, dir, id, advertise); err != nil {
			return nil, err
		}
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, tlsCAFile)) //nolint:gosec // fixed names under the configured dir
	if err != nil {
		return nil, fmt.Errorf("read the fleet CA: %w", err)
	}
	l := &identityLoader{certPath: filepath.Join(dir, tlsCertFile), keyPath: filepath.Join(dir, tlsKeyFile)}
	if _, err := l.get(); err != nil {
		return nil, fmt.Errorf("load this node's fleet identity: %w", err)
	}
	return &replicated.TLS{CAPEM: caPEM, Cert: l.get}, nil
}

// makeFirstIdentity creates the fleet's root CA beside the data and signs the
// first node's certificate with it.
func makeFirstIdentity(cfg *config.Config, dir, id, advertise string) error {
	caDir := filepath.Join(cfg.App.DataDir, "ca") // where CAService looks for it
	var root *ca.CA
	var err error
	if ca.Exists(caDir) {
		root, err = ca.Load(caDir)
	} else {
		root, err = ca.New(caDir, "Pi Controller fleet CA")
	}
	if err != nil {
		return fmt.Errorf("set up the fleet CA: %w", err)
	}
	b, err := services.IssueNodeBundle(root, id, advertise, services.NodeCertTTL)
	if err != nil {
		return err
	}
	return writeIdentity(dir, b)
}

func writeIdentity(dir string, b *services.NodeBundle) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, content := range map[string][]byte{tlsCAFile: b.CAPEM, tlsKeyFile: b.KeyPEM, tlsCertFile: b.CertPEM} {
		if err := writeFileAtomic(filepath.Join(dir, name), content); err != nil {
			return err
		}
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// identityLoader reads the node's key pair, and again when the files change,
// so a renewed certificate is used without a restart.
type identityLoader struct {
	certPath, keyPath string

	mu      sync.Mutex
	pair    *tls.Certificate
	modTime time.Time
}

func (l *identityLoader) get() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := os.Stat(l.certPath)
	if err != nil {
		return nil, err
	}
	if l.pair != nil && st.ModTime().Equal(l.modTime) {
		return l.pair, nil
	}
	pair, err := tls.LoadX509KeyPair(l.certPath, l.keyPath)
	if err != nil {
		return nil, err
	}
	l.pair, l.modTime = &pair, st.ModTime()
	return l.pair, nil
}

// shareCA makes the fleet CA a shared record: the first node publishes its
// root, sealed with the fleet secret, so any serving node can sign
// certificates and approve requests.
func shareCA(cfg *config.Config, svc *services.CAService, repl services.Replicator) error {
	secret, err := os.ReadFile(cfg.Fleet.SecretFile)
	if err != nil || len(secret) == 0 {
		return fmt.Errorf("fleet.secret_file %q could not be read", cfg.Fleet.SecretFile)
	}
	svc.SetReplicator(repl)
	svc.SetSealingSecret(secret)
	if cfg.Fleet.Replication.Bootstrap {
		_, err = svc.Init("")
		return err
	}
	return nil
}
