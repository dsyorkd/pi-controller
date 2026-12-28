// Package ca is Pi Controller's local certificate authority. It creates a
// root CA, signs certificate requests for nodes and UI names, and can export
// the root key encrypted so a fleet can replicate it.
package ca

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	orgName  = "Pi Controller"
	certFile = "ca.crt"
	keyFile  = "ca.key"

	// RootTTL is how long a new root certificate is valid.
	RootTTL = 10 * 365 * 24 * time.Hour
	// MaxLeafTTL caps what Sign will issue.
	MaxLeafTTL = 825 * 24 * time.Hour
	// DefaultLeafTTL is used when SignOptions.TTL is zero.
	DefaultLeafTTL = 90 * 24 * time.Hour
)

// Usage says what a signed certificate may be used for.
type Usage string

// Certificate usages.
const (
	UsageServer Usage = "server"
	UsageClient Usage = "client"
	UsageBoth   Usage = "both"
)

// SignOptions describes the certificate to issue for a request.
type SignOptions struct {
	Names []string // DNS names
	IPs   []net.IP
	URIs  []*url.URL // for example a node identity from NodeURI
	TTL   time.Duration
	Usage Usage // defaults to both
}

// CA is a loaded certificate authority.
type CA struct {
	mu   sync.Mutex
	cert *x509.Certificate
	pem  []byte
	key  *ecdsa.PrivateKey

	// noCheck lets tests sign names outside the constraints, to show that a
	// verifier refuses them without relying on Sign having refused first.
	noCheck bool
}

// New creates a fresh root CA in dir (key written 0600) and returns it.
// It refuses to overwrite an existing CA.
func New(dir, commonName string) (*CA, error) {
	if _, err := os.Stat(filepath.Join(dir, keyFile)); err == nil {
		return nil, errors.New("ca: a CA already exists in " + dir)
	}
	return create(dir, commonName, Constraints{})
}

// NewConstrained is New for a root that may only vouch for the names in k.
// Production roots are made this way: see DefaultConstraints.
func NewConstrained(dir, commonName string, k Constraints) (*CA, error) {
	if _, err := os.Stat(filepath.Join(dir, keyFile)); err == nil {
		return nil, errors.New("ca: a CA already exists in " + dir)
	}
	return create(dir, commonName, k)
}

func create(dir, commonName string, k Constraints) (*CA, error) {
	c, err := generate(commonName, k)
	if err != nil {
		return nil, err
	}
	if err := c.save(dir); err != nil {
		return nil, err
	}
	return c, nil
}

func generate(commonName string, k Constraints) (*CA, error) {
	if commonName == "" {
		commonName = "Pi Controller Fleet CA"
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ca: generate key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName, Organization: []string{orgName}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(RootTTL),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            1, // room for one level of intermediates, one per cluster
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	k.apply(tmpl)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("ca: create root: %w", err)
	}
	return fromDER(der, key)
}

// ErrPublicOnly answers anything that needs the root key when only the root certificate is loaded.
var ErrPublicOnly = errors.New("ca: only the public certificate is loaded here; this node cannot sign")

// PublicRoot loads a root from its certificate alone, for a node that may show and
// hand out the root but never sign with it. Anything that needs the key fails with
// ErrPublicOnly.
func PublicRoot(certPEM []byte) (*CA, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("ca: bad certificate PEM")
	}
	return fromDER(block.Bytes, nil)
}

func fromDER(der []byte, key *ecdsa.PrivateKey) (*CA, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("ca: parse root: %w", err)
	}
	return &CA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

// Load reads the CA from dir.
func Load(dir string) (*CA, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, certFile)) //nolint:gosec // fixed file name under the configured dir
	if err != nil {
		return nil, fmt.Errorf("ca: read cert: %w", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, keyFile)) //nolint:gosec // fixed file name under the configured dir
	if err != nil {
		return nil, fmt.Errorf("ca: read key: %w", err)
	}
	return parse(certPEM, keyPEM)
}

func parse(certPEM, keyPEM []byte) (*CA, error) {
	cb, _ := pem.Decode(certPEM)
	if cb == nil {
		return nil, errors.New("ca: bad certificate PEM")
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, errors.New("ca: bad key PEM")
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca: parse key: %w", err)
	}
	return fromDER(cb.Bytes, key)
}

// Exists reports whether dir holds a CA.
func Exists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, keyFile))
	return err == nil
}

func (c *CA) save(dir string) error {
	if c.key == nil {
		return ErrPublicOnly
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ca: create dir: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(c.key)
	if err != nil {
		return fmt.Errorf("ca: marshal key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	// The certificate first and the key last, each in one step: Exists looks for
	// the key, so a crash between the two leaves "no CA" (which can be made
	// again), never a key without its certificate that nothing can load or replace.
	if err := WriteFileAtomic(filepath.Join(dir, certFile), c.pem, 0o644); err != nil {
		return fmt.Errorf("ca: write cert: %w", err)
	}
	if err := WriteFileAtomic(filepath.Join(dir, keyFile), keyPEM, 0o600); err != nil {
		return fmt.Errorf("ca: write key: %w", err)
	}
	return nil
}

// WriteFileAtomic writes data to a temporary file in the same folder, flushes it to
// disk and renames it over path, so a crash leaves the old file or the new one,
// never half of one. The mode is set on the result even if path already existed
// with a wider one.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Chmod(perm); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Save writes the CA to dir (used after Import).
func (c *CA) Save(dir string) error { return c.save(dir) }

// CACertPEM returns the root certificate in PEM form.
// SameCertificate reports whether der is this CA's own root certificate.
func (c *CA) SameCertificate(der []byte) bool { return bytes.Equal(c.cert.Raw, der) }

func (c *CA) CACertPEM() []byte { return append([]byte(nil), c.pem...) }

// Fingerprint returns the SHA-256 of the root certificate as hex pairs, for
// showing to a person who is asked to trust it.
func (c *CA) Fingerprint() string {
	return hexPairs(sha256.Sum256(c.cert.Raw))
}

// Sign issues a certificate for the public key in csrPEM. The names and IPs
// come from opts, never from the request, so whoever approves decides them.
func (c *CA) Sign(csrPEM []byte, opts SignOptions) ([]byte, error) {
	if c.key == nil {
		return nil, ErrPublicOnly
	}
	csr, err := ParseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	if len(opts.Names) == 0 && len(opts.IPs) == 0 && len(opts.URIs) == 0 {
		return nil, errors.New("ca: at least one name, IP or URI is required")
	}
	ttl := opts.TTL
	if ttl == 0 {
		ttl = DefaultLeafTTL
	}
	if ttl < 0 || ttl > MaxLeafTTL {
		return nil, fmt.Errorf("ca: ttl must be between 0 and %s", MaxLeafTTL)
	}
	if !c.noCheck {
		if err := c.Constraints().Check(opts.Names, opts.IPs); err != nil {
			return nil, err
		}
	}
	usages, err := extUsages(opts.Usage)
	if err != nil {
		return nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	cn := ""
	if len(opts.Names) > 0 {
		cn = opts.Names[0]
	}
	now := time.Now()
	notAfter := now.Add(ttl)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn, Organization: []string{orgName}},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usages,
		DNSNames:     opts.Names,
		IPAddresses:  opts.IPs,
		URIs:         opts.URIs,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, csr.PublicKey, c.key)
	if err != nil {
		return nil, fmt.Errorf("ca: sign: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func extUsages(u Usage) ([]x509.ExtKeyUsage, error) {
	switch u {
	case UsageServer:
		return []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, nil
	case UsageClient:
		return []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, nil
	case UsageBoth, "":
		return []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, nil
	}
	return nil, fmt.Errorf("ca: unknown usage %q", u)
}

// NewKey makes a private key for a node that will ask for a certificate.
func NewKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// KeyPEM encodes a private key.
func KeyPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// NewCSR builds a certificate request for key. The CA decides the names, so
// the request carries only the key and a label.
func NewCSR(key *ecdsa.PrivateKey, label string) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: label}}, key)
	if err != nil {
		return nil, fmt.Errorf("ca: create CSR: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// NeedsRenewal reports whether the certificate in certPEM expires within the window.
func NeedsRenewal(certPEM []byte, window time.Duration) (bool, error) {
	b, _ := pem.Decode(certPEM)
	if b == nil {
		return false, errors.New("ca: bad certificate PEM")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return false, err
	}
	return time.Now().Add(window).After(cert.NotAfter), nil
}

func newSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	if err != nil {
		return nil, fmt.Errorf("ca: serial: %w", err)
	}
	return n, nil
}

func newID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// ParseCSR decodes a PEM certificate request and checks it is signed by its own key.
func ParseCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	if block == nil {
		return nil, errors.New("ca: bad CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca: parse CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("ca: CSR signature: %w", err)
	}
	return csr, nil
}

// IntermediateTTL is how long a cluster's intermediate CA is valid.
const IntermediateTTL = 5 * 365 * 24 * time.Hour

// ErrNoIntermediates is returned for a root made before intermediates existed.
var ErrNoIntermediates = errors.New("ca: this CA was created without room for intermediates; create a new CA to use cluster certificates")

// IntermediateOptions limits what an intermediate may ever sign. A cluster can
// be compromised, so its CA is confined: it can only sign TLS server
// certificates, only for names under Domains, and for no IP addresses (unless
// IPRanges allows some). The limits are critical, so a client that does not
// understand them refuses the certificate rather than ignoring them.
type IntermediateOptions struct {
	Domains  []string     // DNS domains the intermediate may sign names under (required)
	IPRanges []*net.IPNet // IP ranges it may sign for; none means no IP certificates
}

// IssueIntermediate makes a fresh, constrained intermediate CA signed by this
// root, for a cluster to sign its own service certificates with. The root key
// stays here. It returns the intermediate certificate and its private key, PEM.
func (c *CA) IssueIntermediate(commonName string, opts IntermediateOptions) (certPEM, keyPEM []byte, err error) {
	if c.key == nil {
		return nil, nil, ErrPublicOnly
	}
	if c.cert.MaxPathLen != 1 {
		return nil, nil, ErrNoIntermediates
	}
	if len(opts.Domains) == 0 {
		return nil, nil, errors.New("ca: an intermediate needs at least one permitted domain")
	}
	for _, d := range opts.Domains {
		if strings.TrimSpace(d) == "" || strings.ContainsAny(d, " /*") || d == "." {
			return nil, nil, fmt.Errorf("ca: %q is not a usable domain", d)
		}
	}
	if err := c.Constraints().checkIntermediate(opts); err != nil {
		return nil, nil, err
	}
	key, err := NewKey()
	if err != nil {
		return nil, nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	notAfter := now.Add(IntermediateTTL)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName, Organization: []string{orgName}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		// Only TLS servers: a cluster CA must not be able to mint client or node identities.
		ExtKeyUsage:                 []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         opts.Domains,
		// URI names (such as a node identity) must have a host under a permitted
		// domain, which "node" in a node identity never is.
		PermittedURIDomains: opts.Domains,
	}
	if len(opts.IPRanges) > 0 {
		tmpl.PermittedIPRanges = opts.IPRanges
	} else {
		// No IP certificates at all: exclude every address.
		_, v4, _ := net.ParseCIDR("0.0.0.0/0")
		_, v6, _ := net.ParseCIDR("::/0")
		tmpl.ExcludedIPRanges = []*net.IPNet{v4, v6}
	}
	c.mu.Lock()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	c.mu.Unlock()
	if err != nil {
		return nil, nil, fmt.Errorf("ca: sign intermediate: %w", err)
	}
	keyPEM, err = KeyPEM(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM, nil
}

// NodeURIScheme and NodeURIHost mark a certificate as a fleet node's identity:
// pi-controller://node/<id>. Only the root signs these; an intermediate cannot,
// because its URI constraints exclude the host "node".
const (
	NodeURIScheme = "pi-controller"
	NodeURIHost   = "node"
)

// NodeURI returns the identity URI for the node with the given id.
func NodeURI(id string) *url.URL {
	return &url.URL{Scheme: NodeURIScheme, Host: NodeURIHost, Path: "/" + id}
}

// NodeID returns the node id in a certificate's identity URI, if it has one.
func NodeID(cert *x509.Certificate) (string, bool) {
	for _, u := range cert.URIs {
		if u.Scheme == NodeURIScheme && u.Host == NodeURIHost && len(u.Path) > 1 {
			return strings.TrimPrefix(u.Path, "/"), true
		}
	}
	return "", false
}
