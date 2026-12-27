// Package catrust puts the fleet CA into an operating system's trust store, so
// tools on a node (curl, git, container runtimes, K3s) accept certificates the
// CA signed.
package catrust

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// fileName is the one file older versions wrote. Newer ones write a file per certificate, named by its fingerprint, so a
// node can trust the old and the new root together while a root is being replaced.
const (
	fileName   = "pi-controller-ca.crt"
	filePrefix = "pi-controller-ca-"
	fileSuffix = ".crt"
)

// Store describes where a distribution keeps extra CA certificates and how to
// refresh its bundle.
type Store struct {
	Dir     string   // directory for the certificate file
	Refresh []string // command that rebuilds the bundle
}

// Debian and Redhat are the two layouts Raspberry Pi OS, Ubuntu, Fedora and
// friends use.
var (
	Debian = Store{Dir: "/usr/local/share/ca-certificates", Refresh: []string{"update-ca-certificates"}}
	Redhat = Store{Dir: "/etc/pki/ca-trust/source/anchors", Refresh: []string{"update-ca-trust", "extract"}}
)

// Detect picks the store this machine uses, or an error if neither fits.
func Detect() (Store, error) {
	if _, err := exec.LookPath("update-ca-certificates"); err == nil {
		return Debian, nil
	}
	if _, err := exec.LookPath("update-ca-trust"); err == nil {
		return Redhat, nil
	}
	return Store{}, errors.New("this system has neither update-ca-certificates nor update-ca-trust; add the CA certificate to your trust store by hand")
}

// Fingerprint returns the SHA-256 of the first certificate in certPEM as
// upper-case hex pairs, the same form the UI shows.
func Fingerprint(certPEM []byte) (string, error) {
	cert, err := parseOne(certPEM)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(cert.Raw)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":"), nil
}

// NormalizeFingerprint upper-cases a fingerprint and puts colons between pairs.
func NormalizeFingerprint(fp string) string {
	fp = strings.ToUpper(strings.NewReplacer(":", "", " ", "", "-", "").Replace(fp))
	var parts []string
	for i := 0; i+2 <= len(fp); i += 2 {
		parts = append(parts, fp[i:i+2])
	}
	return strings.Join(parts, ":")
}

// parseOne parses a PEM that holds exactly one certificate and nothing else. A
// bundle, or a certificate followed by other blocks or text, is refused: only
// the first block would be checked against a fingerprint, so anything after it
// would be trusted unchecked.
func parseOne(certPEM []byte) (*x509.Certificate, error) {
	b, rest := pem.Decode(certPEM)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("not a PEM certificate")
	}
	if len(strings.TrimSpace(string(rest))) != 0 {
		return nil, errors.New("the file holds more than one certificate (or trailing data): give exactly one")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, err
	}
	if !cert.IsCA {
		return nil, errors.New("this certificate is not a certificate authority")
	}
	return cert, nil
}

// UnverifiedClient is the one place in the program that talks to a controller
// without checking its TLS certificate. A controller's own certificate is often
// self-signed, so it cannot be checked; callers must authenticate what comes back
// by other means (the CA fingerprint for Fetch, the pinned CA and the node's own
// key for an enrolment) and must never send a secret over it.
func UnverifiedClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{TLSClientConfig: UnverifiedTLS(nil)},
	}
}

// UnverifiedTLS is the TLS client configuration behind UnverifiedClient, and
// the only place that turns certificate verification off. Go has no other way
// to pin a self-signed certificate by its fingerprint. When check is set it is
// called with the server's leaf certificate (DER) and a non-nil error ends the
// handshake, so a pin is enforced; with nil the caller takes the risk.
func UnverifiedTLS(check func(leafDER []byte) error) *tls.Config {
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} //nolint:gosec // the single documented exception; see above
	if check != nil {
		// VerifyConnection runs on every handshake, resumed ones included.
		cfg.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("the server sent no certificate")
			}
			return check(state.PeerCertificates[0].Raw)
		}
	}
	return cfg
}

// Fetch downloads the CA certificate from a controller and checks it against
// the fingerprint you were given. The connection itself is not verified, since
// the controller's own certificate may be self-signed: the fingerprint is what
// you trust, so it is required.
func Fetch(controller, wantFingerprint string) ([]byte, error) {
	return FetchWhich(controller, wantFingerprint, "")
}

// FetchWhich is Fetch for one of the roots of a replacement: "next" is the new root before it signs, "old" the root
// being replaced. "" and "current" are the root that signs now. The fingerprint check is the same for each.
func FetchWhich(controller, wantFingerprint, which string) ([]byte, error) {
	if wantFingerprint == "" {
		return nil, errors.New("a fingerprint is required: copy it from the Certificates page")
	}
	query := ""
	switch which {
	case "", "current":
	case "next", "old":
		query = "?which=" + which
	default:
		return nil, fmt.Errorf("--which must be current, next or old, not %q", which)
	}
	client := UnverifiedClient(15 * time.Second)
	resp, err := client.Get(strings.TrimRight(controller, "/") + "/api/v1/ca/certificate" + query)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the controller answered %s (has the CA been created?)", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	cert, err := parseOne(body)
	if err != nil {
		return nil, err
	}
	body = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}) // only what was checked
	got, err := Fingerprint(body)
	if err != nil {
		return nil, err
	}
	if got != NormalizeFingerprint(wantFingerprint) {
		return nil, fmt.Errorf("fingerprint mismatch: the controller's CA is %s, you expected %s", got, NormalizeFingerprint(wantFingerprint))
	}
	return body, nil
}

// Add writes the certificate into the store, in a file named by its fingerprint, and refreshes the bundle. Other
// certificates already there stay, so a node trusts the old and the new root together during a replacement. A file an
// older version wrote for the same certificate is replaced by the new one. run is how the refresh command is executed
// (nil runs it for real).
func (s Store) Add(certPEM []byte, run func(...string) error) error {
	cert, err := parseOne(certPEM)
	if err != nil {
		return err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}) // write what was parsed, nothing else
	fp, err := Fingerprint(certPEM)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil { //nolint:gosec // system trust directory
		return err
	}
	if err := os.WriteFile(filepath.Join(s.Dir, nameFor(fp)), certPEM, 0o644); err != nil { //nolint:gosec // a CA certificate is public
		return err
	}
	if _, err := s.removeMatching(func(have string) bool { return have == fp }, fileName); err != nil { // the older single file
		return err
	}
	return s.refresh(run)
}

// nameFor is the file a certificate with this fingerprint is kept in.
func nameFor(fp string) string {
	return filePrefix + strings.ToLower(strings.ReplaceAll(NormalizeFingerprint(fp), ":", ""))[:16] + fileSuffix
}

// ours lists the files this package wrote: the older single file and one per fingerprint.
func (s Store) ours() []string {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && (n == fileName || (strings.HasPrefix(n, filePrefix) && strings.HasSuffix(n, fileSuffix))) {
			names = append(names, n)
		}
	}
	return names
}

// removeMatching deletes our files whose certificate matches, limited to the names given when there are any. A file that
// cannot be read as a certificate never matches.
func (s Store) removeMatching(match func(fp string) bool, only ...string) (int, error) {
	removed := 0
	for _, n := range s.ours() {
		if len(only) > 0 && n != only[0] {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.Dir, n))
		if err != nil {
			continue
		}
		fp, err := Fingerprint(raw)
		if err != nil || !match(fp) {
			continue
		}
		if err := os.Remove(filepath.Join(s.Dir, n)); err != nil && !os.IsNotExist(err) {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// RemoveFingerprint takes the one certificate with this fingerprint out of the store and refreshes the bundle. It
// removes only what this package added, and fails when there is no such certificate, so a typo changes nothing.
func (s Store) RemoveFingerprint(fingerprint string, run func(...string) error) error {
	want := NormalizeFingerprint(fingerprint)
	n, err := s.removeMatching(func(fp string) bool { return fp == want })
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no certificate with fingerprint %s was added by pi ca trust on this node", want)
	}
	return s.refresh(run)
}

// Remove takes every certificate this package added out of the store and refreshes the bundle.
func (s Store) Remove(run func(...string) error) error {
	if _, err := s.removeMatching(func(string) bool { return true }); err != nil {
		return err
	}
	return s.refresh(run)
}

// Installed reports whether any certificate this package added is in the store.
func (s Store) Installed() bool {
	return len(s.ours()) > 0
}

// Has reports whether the certificate with this fingerprint is in the store.
func (s Store) Has(fingerprint string) bool {
	want := NormalizeFingerprint(fingerprint)
	for _, n := range s.ours() {
		if raw, err := os.ReadFile(filepath.Join(s.Dir, n)); err == nil {
			if fp, err := Fingerprint(raw); err == nil && fp == want {
				return true
			}
		}
	}
	return false
}

func (s Store) refresh(run func(...string) error) error {
	if run == nil {
		run = func(args ...string) error {
			out, err := exec.Command(args[0], args[1:]...).CombinedOutput() //nolint:gosec // fixed commands from Debian/Redhat
			if err != nil {
				return fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	return run(s.Refresh...)
}
