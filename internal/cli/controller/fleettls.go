package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// A node's identity is two files: ca.pem, and node.pem holding the node's
// certificate followed by its private key. One file for the pair means a renewal
// is a single rename, so a reader never sees a certificate with the wrong key.
const (
	tlsCAFile   = "ca.pem"
	tlsNodeFile = "node.pem"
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
	l := &identityLoader{path: filepath.Join(dir, tlsNodeFile)}
	caPEM, err := readIdentity(dir, l)
	if err != nil {
		// Only the first node may make its own identity; and when its files are
		// missing or half-written it simply makes them again.
		if !cfg.Fleet.Replication.Bootstrap {
			return nil, fmt.Errorf("this node has no usable fleet identity in %s (%v). Ask an admin of the fleet for an enrolment token "+
				"(POST /api/v1/fleet/enrol-tokens with {\"id\": %q, \"address\": %q}) and run `pi fleet enrol` on this node",
				dir, err, id, advertise)
		}
		if err := makeFirstIdentity(cfg, dir, id, advertise); err != nil {
			return nil, err
		}
		if caPEM, err = readIdentity(dir, l); err != nil {
			return nil, fmt.Errorf("load the new fleet identity: %w", err)
		}
	}
	return &replicated.TLS{CAPEM: caPEM, Cert: l.get, JoinVia: cfg.Fleet.Replication.JoinVia}, nil
}

// readIdentity checks that the CA and the node's key pair are all there and fit
// together, and returns the CA certificate.
func readIdentity(dir string, l *identityLoader) ([]byte, error) {
	caPEM, err := os.ReadFile(filepath.Join(dir, tlsCAFile)) //nolint:gosec // fixed names under the configured dir
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", tlsCAFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%s is not a certificate", tlsCAFile)
	}
	if _, err := l.get(); err != nil {
		return nil, fmt.Errorf("load %s: %w", tlsNodeFile, err)
	}
	return caPEM, nil
}

// makeFirstIdentity creates the fleet's root CA beside the data and signs the
// first node's certificate with it.
func makeFirstIdentity(cfg *config.Config, dir, id, advertise string) error {
	caDir := filepath.Join(cfg.App.DataDir, "ca") // where CAService looks for it
	var root *ca.CA
	var err error
	limits, err := rootLimits(cfg, "")
	if err != nil {
		return fmt.Errorf("set up the fleet CA: %w", err)
	}
	if ca.Exists(caDir) {
		root, err = ca.Load(caDir)
	} else {
		root, err = ca.NewConstrained(caDir, "Pi Controller fleet CA", limits)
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
	if err := writeFileAtomic(filepath.Join(dir, tlsCAFile), b.CAPEM); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, tlsNodeFile), nodePEM(b.CertPEM, b.KeyPEM))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// nodePEM puts a certificate and its key in one file.
func nodePEM(certPEM, keyPEM []byte) []byte {
	out := append([]byte(nil), certPEM...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, keyPEM...)
}

// identityLoader reads the node's key pair, and again when the file changes, so
// a renewed certificate is used without a restart. If the file is ever
// unreadable it keeps serving the last pair that worked.
type identityLoader struct {
	path string

	mu      sync.Mutex
	pair    *tls.Certificate
	modTime time.Time
}

func (l *identityLoader) get() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := os.Stat(l.path)
	if err == nil && l.pair != nil && st.ModTime().Equal(l.modTime) {
		return l.pair, nil
	}
	var pair tls.Certificate
	if err == nil {
		pair, err = tls.LoadX509KeyPair(l.path, l.path)
	}
	if err != nil {
		if l.pair != nil {
			return l.pair, nil
		}
		return nil, err
	}
	l.pair, l.modTime = &pair, st.ModTime()
	return l.pair, nil
}

// shareCA makes the fleet CA a shared record: the first node publishes its
// root, sealed with the fleet secret, so any serving node can sign
// certificates and approve requests.
func shareCA(cfg *config.Config, svc *services.CAService, repl services.Replicator) error {
	// Weakness was judged (and warned about) when replication started.
	keys, _, err := fleetsecret.LoadKeyset(cfg.Fleet.SecretFile)
	if err != nil {
		return fmt.Errorf("fleet.secret_file: %w", err)
	}
	svc.SetReplicator(repl)
	svc.SetJoiner(!cfg.Fleet.Replication.Bootstrap)
	sealKeys := keys.DeriveAll(caSealLabel)
	legacy := sealKeys[1:] // older generations open what was sealed before the secret was changed
	if keys.Current().N == 0 && !keys.FromFile {
		if old, lerr := fleetsecret.Legacy(cfg.Fleet.SecretFile); lerr == nil {
			legacy = append(legacy, old)
		}
	}
	svc.SetSealingSecret(sealKeys[0], legacy...)
	if rc := cfg.Fleet.Replication; rc.CAHolderKeys {
		id, _, _, ierr := replicationIdentity(cfg)
		if ierr != nil {
			return ierr
		}
		if err := svc.EnableHolderKeys(id, filepath.Join(cfg.App.DataDir, "ca-holder"), rc.Bootstrap || rc.CAHolder); err != nil {
			return fmt.Errorf("fleet.replication.ca_holder_keys: %w", err)
		}
	}
	if cfg.Fleet.Replication.Bootstrap {
		_, err = svc.Init("")
		return err
	}
	return nil
}

// shareCAWait is how long a restarted node waits to hear who the leader is
// before giving up on publishing its CA records.
const shareCAWait = 30 * time.Second

// shareCAWhenLeaderKnown runs shareCA, trying again while the node has no
// leader. A node that has just restarted does not know the leader until its
// first heartbeat, and a whole fleet starting together has none until two nodes
// are up, so a write at start-up (publishing a holder record, say) would stop
// the controller for no lasting reason.
func shareCAWhenLeaderKnown(cfg *config.Config, svc *services.CAService, repl services.Replicator, wait time.Duration) error {
	return retryWithoutLeader(wait, time.Second, func() error { return shareCA(cfg, svc, repl) })
}

// retryWithoutLeader runs fn again, every pause until wait has passed, while it
// fails only because the fleet has no leader. Any other result is returned.
func retryWithoutLeader(wait, pause time.Duration, fn func() error) error {
	deadline := time.Now().Add(wait)
	for {
		err := fn()
		var nl replicated.ErrNotLeader
		if err == nil || !errors.As(err, &nl) || nl.Leader != "" || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(pause)
	}
}

const (
	renewWindow      = 90 * 24 * time.Hour // renew when this close to expiry
	renewCheckPeriod = 6 * time.Hour
)

// startCertRenewal renews this node's certificate before it expires, by asking
// the leader to sign a fresh one, until ctx ends.
func startCertRenewal(ctx context.Context, cfg *config.Config, node *replicated.Node, holders func() []string, status *services.CertStatus, pinSelf func(certPEM []byte) error, log logger.Interface) {
	dir := tlsDir(cfg)
	go func() {
		t := time.NewTimer(time.Minute) // soon after start-up, once there is a leader
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if raw, rerr := os.ReadFile(filepath.Join(dir, tlsNodeFile)); rerr == nil { //nolint:gosec // fixed name under the configured dir
				if perr := pinSelf(raw); perr != nil {
					log.WithError(perr).Warn("Could not pin this node's own key in the fleet's records")
				}
			}
			err := renewIfDue(dir, node, holders)
			expires, _ := certExpiry(filepath.Join(dir, tlsNodeFile))
			status.Record(expires, err)
			if err != nil {
				log.WithError(err).Warn("Could not renew this node's fleet certificate")
			}
			if left := time.Until(expires); !expires.IsZero() && left < identityWarnWindow {
				log.WithField("days_left", int(left.Hours()/24)).Warn("This node's fleet certificate is close to expiring and has not been renewed")
			}
			t.Reset(renewCheckPeriod)
		}
	}()
}

func renewIfDue(dir string, node *replicated.Node, holders func() []string) error {
	path := filepath.Join(dir, tlsNodeFile)
	raw, err := os.ReadFile(path) //nolint:gosec // fixed name under the configured dir
	if err != nil {
		return err
	}
	due, err := ca.NeedsRenewal(raw, renewWindow)
	if err != nil || !due {
		return err
	}
	key, err := ca.NewKey()
	if err != nil {
		return err
	}
	csr, err := ca.NewCSR(key, "node")
	if err != nil {
		return err
	}
	fresh, err := node.RenewCertificateFrom(holders(), csr, 30*time.Second)
	if err != nil {
		return err
	}
	keyPEM, err := ca.KeyPEM(key)
	if err != nil {
		return err
	}
	// Certificate and key replace the old pair in one rename.
	return writeFileAtomic(path, nodePEM(fresh, keyPEM))
}

// certExpiry reads when the certificate at the head of a node.pem runs out.
func certExpiry(path string) (time.Time, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // fixed name under the configured dir
	if err != nil {
		return time.Time{}, err
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		return time.Time{}, fmt.Errorf("no certificate in %s", path)
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	return cert.NotAfter, nil
}

// rootLimits is what a root made now may sign: the defaults, what the config adds
// (fleet.ca_extra_domains, fleet.ca_extra_ranges), and the fleet's DNS domain when
// one is set. It is read once, when the root is made.
func rootLimits(cfg *config.Config, fleetDomain string) (ca.Constraints, error) {
	domains := append([]string(nil), cfg.Fleet.CAExtraDomains...)
	if fleetDomain != "" {
		domains = append(domains, fleetDomain)
	}
	return ca.DefaultConstraints().Extend(domains, cfg.Fleet.CAExtraRanges)
}
