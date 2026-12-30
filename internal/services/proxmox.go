package services

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/catrust"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	settingProxmoxURL    = "proxmox.url"
	settingProxmoxToken  = "proxmox.token_id"
	settingProxmoxSecret = "proxmox.token_secret"
	// settingProxmoxPin is the SHA-256 of the server's certificate that the admin
	// confirmed. Without it the certificate must chain to a CA this machine trusts.
	settingProxmoxPin = "proxmox.cert_pin"

	// proxmoxSecretAAD ties the sealed token to its own setting.
	proxmoxSecretAAD = "settings/" + settingProxmoxSecret

	// proxmoxListTTL is how long the list of hosts and guests is reused: it is
	// one request, and it is what makes a start, a stop or a new guest show up.
	proxmoxListTTL = 20 * time.Second
	// proxmoxDetailTTL is how long a guest's network cards and a host's bridges
	// are reused. They change rarely and cost one request each.
	proxmoxDetailTTL = 3 * time.Minute
	// proxmoxMaxGuests caps the guests whose network cards are read.
	proxmoxMaxGuests = 200
	proxmoxWorkers   = 4
	proxmoxCallLimit = 6 * time.Second
	proxmoxMaxBody   = 8 << 20
)

// ErrProxmoxRejected means the server answered but did not accept the token, or
// the token may not read what was asked for.
var ErrProxmoxRejected = errors.New("Proxmox rejected the API token")

// ErrProxmoxUnreachable means the server could not be reached or answered badly.
var ErrProxmoxUnreachable = errors.New("Proxmox server unreachable")

// ProxmoxCertError is a certificate the controller will not accept. The token is
// never sent over such a connection.
type ProxmoxCertError struct {
	// Fingerprint is the SHA-256 of the certificate the server presented.
	Fingerprint string
	// Changed is true when a certificate was saved for this server and the
	// server now presents a different one.
	Changed bool
}

func (e *ProxmoxCertError) Error() string {
	if e.Changed {
		return "the server's certificate is not the one saved for it; if it was replaced on purpose, check its fingerprint and save the connection again"
	}
	return "the server's certificate is not signed by a certificate authority this controller trusts; compare its fingerprint with the one Proxmox shows, then trust it"
}

var (
	proxmoxTokenRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}@[A-Za-z0-9._-]{1,64}![A-Za-z0-9._-]{1,64}$`)
	proxmoxSecretRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)
)

// ProxmoxStatus is what the settings screen may see. The token secret is never included.
type ProxmoxStatus struct {
	URL        string `json:"url"`
	TokenID    string `json:"token_id"`
	HasSecret  bool   `json:"has_secret"`
	Configured bool   `json:"configured"`
	// Pinned says the server's certificate is the one the admin confirmed.
	Pinned bool `json:"pinned"`
	// Fingerprint is the SHA-256 of the confirmed certificate (public).
	Fingerprint string `json:"fingerprint,omitempty"`
	// Warning is something the person saving the connection should know.
	Warning string `json:"warning,omitempty"`
}

// ProxmoxSettings is a request to change the saved connection. A nil Secret or
// Fingerprint keeps what is saved; an empty Fingerprint clears the pin.
type ProxmoxSettings struct {
	URL         string  `json:"url"`
	TokenID     string  `json:"token_id"`
	Secret      *string `json:"secret"`
	Fingerprint *string `json:"fingerprint"`
}

// ProxmoxCertInfo describes the certificate a server presents. It comes from a
// handshake alone: nothing secret is sent.
type ProxmoxCertInfo struct {
	Fingerprint string    `json:"fingerprint"`
	Subject     string    `json:"subject"`
	Issuer      string    `json:"issuer"`
	NotAfter    time.Time `json:"not_after"`
	SelfSigned  bool      `json:"self_signed"`
	// Trusted says the certificate already chains to a CA this controller trusts
	// and matches the address, so no pin is needed.
	Trusted bool `json:"trusted"`
}

// ProxmoxService stores the Proxmox connection and reads the server's inventory.
// It only ever reads.
type ProxmoxService struct {
	replication
	db  *storage.Database
	box *SecretBox

	fetchMu sync.Mutex // one inventory read at a time

	mu      sync.Mutex // guards everything below
	gen     int        // bumped when the connection changes, so an old read cannot be stored
	cached  *ProxmoxInventory
	cacheAt time.Time
	guests  map[string]proxmoxGuestDetail
	hosts   map[string]proxmoxHostDetail
}

// NewProxmoxService creates the service. The secret key is the one next to the database.
func NewProxmoxService(db *storage.Database) (*ProxmoxService, error) {
	box, err := secretBoxFor(db)
	if err != nil {
		return nil, err
	}
	return &ProxmoxService{db: db, box: box, guests: map[string]proxmoxGuestDetail{}, hosts: map[string]proxmoxHostDetail{}}, nil
}

func (s *ProxmoxService) get(key string) (string, error) {
	v, _, err := readSetting(s.db.DB(), key)
	return v, err
}

func (s *ProxmoxService) put(key, value string) error {
	return putSetting(s.db.DB(), s.repl, key, value)
}

// Status reports what is saved without revealing the token secret.
func (s *ProxmoxService) Status() (ProxmoxStatus, error) {
	var st ProxmoxStatus
	var secret string
	for _, f := range []struct {
		key string
		to  *string
	}{{settingProxmoxURL, &st.URL}, {settingProxmoxToken, &st.TokenID}, {settingProxmoxSecret, &secret}, {settingProxmoxPin, &st.Fingerprint}} {
		v, err := s.get(f.key)
		if err != nil {
			return ProxmoxStatus{}, err
		}
		*f.to = v
	}
	st.HasSecret = secret != ""
	st.Configured = st.URL != "" && st.TokenID != "" && st.HasSecret
	st.Pinned = st.Fingerprint != ""
	if st.Configured && !st.Pinned {
		st.Warning = "The server's certificate must be signed by a certificate authority this controller trusts. Proxmox makes its own by default: use Check certificate, compare the fingerprint with the one Proxmox shows, and trust it."
	}
	return st, nil
}

// cleanProxmoxURL accepts "192.168.4.20", "pve.lan:8006" or "https://pve.lan:8006"
// and returns the origin. Plain http is refused: the token would cross the network
// in the clear. Credentials and paths are refused too.
func cleanProxmoxURL(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", fmt.Errorf("%w: the Proxmox address is required", ErrInvalidInput)
	}
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	u, err := url.Parse(text)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("%w: the Proxmox address must be a host name or address", ErrInvalidInput)
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("%w: Proxmox is reached over https only, so the token never crosses the network in clear", ErrInvalidInput)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: the address must not contain a username or password", ErrInvalidInput)
	}
	if p := strings.Trim(u.Path, "/"); p != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: give just the address, without a path", ErrInvalidInput)
	}
	port := u.Port()
	if port == "" {
		port = "8006"
	}
	return "https://" + net.JoinHostPort(u.Hostname(), port), nil
}

// Save stores the connection. The secret is sealed; leaving Secret nil keeps the old one.
func (s *ProxmoxService) Save(in ProxmoxSettings) (ProxmoxStatus, error) {
	clean, err := cleanProxmoxURL(in.URL)
	if err != nil {
		return ProxmoxStatus{}, err
	}
	tokenID := strings.TrimSpace(in.TokenID)
	if !proxmoxTokenRe.MatchString(tokenID) {
		return ProxmoxStatus{}, fmt.Errorf("%w: the token ID looks like user@realm!tokenname", ErrInvalidInput)
	}
	oldURL, err := s.get(settingProxmoxURL)
	if err != nil {
		return ProxmoxStatus{}, err
	}
	// The saved secret belongs to the server it was made for. Another address
	// needs it typed again, or it would be sent to a host that never had it.
	moved := oldURL != "" && oldURL != clean
	if moved && in.Secret == nil {
		return ProxmoxStatus{}, fmt.Errorf("%w: the address changed, so enter the token secret again; the saved one is not sent to a different address", ErrInvalidInput)
	}
	// Check the whole request before anything is changed.
	var sealed string
	if in.Secret != nil {
		secret := strings.TrimSpace(*in.Secret)
		if !proxmoxSecretRe.MatchString(secret) {
			return ProxmoxStatus{}, fmt.Errorf("%w: the token secret is empty or not valid", ErrInvalidInput)
		}
		if sealed, err = s.box.SealBound(secret, proxmoxSecretAAD); err != nil {
			return ProxmoxStatus{}, err
		}
	} else if has, err := s.get(settingProxmoxSecret); err != nil {
		return ProxmoxStatus{}, err
	} else if has == "" {
		return ProxmoxStatus{}, fmt.Errorf("%w: enter the token secret", ErrInvalidInput)
	}
	pin := ""
	switch {
	case in.Fingerprint != nil && strings.TrimSpace(*in.Fingerprint) != "":
		if pin, err = normalizeFingerprint(*in.Fingerprint); err != nil {
			return ProxmoxStatus{}, fmt.Errorf("%w: a SHA-256 fingerprint has 64 hex digits", ErrInvalidInput)
		}
	case in.Fingerprint == nil && !moved:
		if pin, err = s.get(settingProxmoxPin); err != nil {
			return ProxmoxStatus{}, err
		}
	}
	if in.Secret != nil {
		if err := s.put(settingProxmoxSecret, sealed); err != nil {
			return ProxmoxStatus{}, err
		}
	}
	if pin == "" {
		if err := deleteSettings(s.db.DB(), s.repl, settingProxmoxPin); err != nil {
			return ProxmoxStatus{}, err
		}
	} else if err := s.put(settingProxmoxPin, pin); err != nil {
		return ProxmoxStatus{}, err
	}
	if err := s.put(settingProxmoxURL, clean); err != nil {
		return ProxmoxStatus{}, err
	}
	if err := s.put(settingProxmoxToken, tokenID); err != nil {
		return ProxmoxStatus{}, err
	}
	s.invalidate()
	return s.Status()
}

// Forget removes the saved connection, the secret and the pin.
func (s *ProxmoxService) Forget() error {
	err := deleteSettings(s.db.DB(), s.repl, settingProxmoxURL, settingProxmoxToken, settingProxmoxSecret, settingProxmoxPin)
	s.invalidate()
	return err
}

func (s *ProxmoxService) invalidate() {
	s.mu.Lock()
	s.gen++
	s.cached = nil
	s.guests = map[string]proxmoxGuestDetail{}
	s.hosts = map[string]proxmoxHostDetail{}
	s.mu.Unlock()
}

func (s *ProxmoxService) client() (*proxmoxClient, error) {
	st, err := s.Status()
	if err != nil {
		return nil, err
	}
	if !st.Configured {
		return nil, fmt.Errorf("%w: Proxmox isn't set up yet", ErrNotFound)
	}
	sealed, err := s.get(settingProxmoxSecret)
	if err != nil {
		return nil, err
	}
	secret, err := s.box.OpenBound(sealed, proxmoxSecretAAD)
	if err != nil {
		return nil, fmt.Errorf("saved Proxmox token can't be read, enter it again: %w", err)
	}
	return newProxmoxClient(st.URL, st.TokenID, secret, st.Fingerprint), nil
}

// CheckCertificate reads the certificate a server presents, so the person can
// compare its fingerprint with the one Proxmox shows before trusting it. Only a
// TLS handshake is made; no token exists in it.
func (s *ProxmoxService) CheckCertificate(ctx context.Context, rawURL string) (*ProxmoxCertInfo, error) {
	clean, err := cleanProxmoxURL(rawURL)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(clean)
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: proxmoxCallLimit}, Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}}
	cctx, cancel := context.WithTimeout(ctx, proxmoxCallLimit)
	defer cancel()
	conn, err := d.DialContext(cctx, "tcp", u.Host)
	var leaf *x509.Certificate
	trusted := err == nil
	if err == nil {
		leaf = conn.(*tls.Conn).ConnectionState().PeerCertificates[0]
		_ = conn.Close()
	} else {
		var cve *tls.CertificateVerificationError
		if !errors.As(err, &cve) || len(cve.UnverifiedCertificates) == 0 {
			return nil, fmt.Errorf("%w: %v", ErrProxmoxUnreachable, err)
		}
		leaf = cve.UnverifiedCertificates[0]
	}
	sum := sha256.Sum256(leaf.Raw)
	return &ProxmoxCertInfo{
		Fingerprint: hex.EncodeToString(sum[:]), Subject: leaf.Subject.String(), Issuer: leaf.Issuer.String(),
		NotAfter: leaf.NotAfter, SelfSigned: leaf.Subject.String() == leaf.Issuer.String(), Trusted: trusted,
	}, nil
}

// proxmoxClient talks to Proxmox's REST API with an API token. It can only GET.
type proxmoxClient struct {
	base string
	auth string
	http *http.Client
}

// newProxmoxClient builds a client for one server. With pin set the server's
// certificate must be exactly that one (and its chain is not consulted, as
// Proxmox makes a self-signed one); without it the certificate must chain to a
// trusted CA and match the address. Either way a connection that fails the check
// ends before the token is sent.
func newProxmoxClient(base, tokenID, secret, pin string) *proxmoxClient {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if pin != "" {
		cfg = catrust.UnverifiedTLS(func(der []byte) error {
			sum := sha256.Sum256(der)
			if fp := hex.EncodeToString(sum[:]); !strings.EqualFold(fp, pin) {
				return &ProxmoxCertError{Fingerprint: fp, Changed: true}
			}
			return nil
		})
	}
	return &proxmoxClient{
		base: base + "/api2/json",
		auth: "PVEAPIToken=" + tokenID + "=" + secret,
		http: &http.Client{
			Timeout:       proxmoxCallLimit,
			Transport:     &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: false, MaxIdleConnsPerHost: proxmoxWorkers},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// get reads one resource and decodes the "data" part of the answer into out.
func (c *proxmoxClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		var ce *ProxmoxCertError
		if errors.As(err, &ce) {
			return ce
		}
		var cve *tls.CertificateVerificationError
		if errors.As(err, &cve) && len(cve.UnverifiedCertificates) > 0 {
			sum := sha256.Sum256(cve.UnverifiedCertificates[0].Raw)
			return &ProxmoxCertError{Fingerprint: hex.EncodeToString(sum[:])}
		}
		return fmt.Errorf("%w: %v", ErrProxmoxUnreachable, err)
	}
	body, rerr := io.ReadAll(io.LimitReader(res.Body, proxmoxMaxBody))
	_ = res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return ErrProxmoxRejected
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("%w: the server answered %d for %s", ErrProxmoxUnreachable, res.StatusCode, path)
	case rerr != nil:
		return fmt.Errorf("%w: %v", ErrProxmoxUnreachable, rerr)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data) == 0 {
		return fmt.Errorf("%w: unexpected answer for %s", ErrProxmoxUnreachable, path)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("%w: unexpected answer for %s", ErrProxmoxUnreachable, path)
	}
	return nil
}
