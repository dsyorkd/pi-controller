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
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	settingUnifiURL      = "unifi.url"
	settingUnifiKey      = "unifi.api_key"
	settingUnifiInsecure = "unifi.insecure_tls"
	settingUnifiChanges  = "unifi.allow_changes"
	// settingUnifiPin is the SHA-256 of the console's certificate, kept when the
	// console uses a self-signed one. It is learnt at the first connection and
	// every later connection must present the same certificate.
	settingUnifiPin = "unifi.cert_pin"

	unifiCacheTTL  = 30 * time.Second
	unifiPageSize  = 200
	unifiMaxPages  = 20
	unifiMaxBody   = 4 << 20
	unifiAPIPrefix = "/proxy/network/integration"
)

// ErrUnifiRejected means the console answered but did not accept the API key.
var ErrUnifiRejected = errors.New("UniFi rejected the API key")

// ErrUnifiUnreachable means the console could not be reached or answered badly.
var ErrUnifiUnreachable = errors.New("UniFi console unreachable")

// UnifiStatus is what the settings screen may see. The key is never included.
type UnifiStatus struct {
	URL         string `json:"url"`
	HasKey      bool   `json:"has_key"`
	InsecureTLS bool   `json:"insecure_tls"`
	Configured  bool   `json:"configured"`
	// AllowChanges is the switch for writes. Off by default: with it off Pi
	// Controller only reads from the console.
	AllowChanges bool `json:"allow_changes"`
	// Fingerprint is the SHA-256 of the certificate saved for a self-signed
	// console (public, not a secret): compare it with the one the console shows.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Pinned says a self-signed console's certificate is remembered and checked.
	Pinned bool `json:"pinned"`
	// Warning is something the person saving the connection should know.
	Warning string `json:"warning,omitempty"`
}

// UnifiSettings is a request to change the saved connection. A nil APIKey keeps
// the saved key.
type UnifiSettings struct {
	URL         string  `json:"url"`
	APIKey      *string `json:"api_key"`
	InsecureTLS bool    `json:"insecure_tls"`
	// AllowChanges lets Pi Controller write to the console (for example DNS
	// forwarding for the fleet domain). Nil keeps the saved choice.
	AllowChanges *bool `json:"allow_changes"`
	// ForgetPin makes the next connection trust the console's certificate again,
	// for a console whose certificate was replaced on purpose.
	ForgetPin bool `json:"forget_pin"`
}

// UnifiDevice is a router, switch or access point UniFi manages.
type UnifiDevice struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Model    string   `json:"model"`
	MAC      string   `json:"mac"`
	IP       string   `json:"ip"`
	State    string   `json:"state"`
	Features []string `json:"features"`
	Kind     string   `json:"kind"` // router, switch or ap
}

// UnifiNetwork is a network (VLAN) defined in UniFi.
type UnifiNetwork struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	VLANID     int    `json:"vlan_id"`
	Management string `json:"management"`
	Enabled    bool   `json:"enabled"`
}

// UnifiInventory is what a read-only discovery found.
type UnifiInventory struct {
	Site     string         `json:"site"`
	Devices  []UnifiDevice  `json:"devices"`
	Networks []UnifiNetwork `json:"networks"`
}

// UnifiService stores the UniFi connection and reads the console's inventory.
type UnifiService struct {
	replication
	db  *storage.Database
	box *SecretBox

	pinMu    sync.Mutex // serialises the first store of a pin
	mu       sync.Mutex
	cached   *UnifiInventory
	cachedAt time.Time
}

// NewUnifiService creates the service. The secret key sits next to the database
// file, or lives in memory for an in-memory database.
func NewUnifiService(db *storage.Database) (*UnifiService, error) {
	box, err := secretBoxFor(db)
	if err != nil {
		return nil, err
	}
	return &UnifiService{db: db, box: box}, nil
}

// secretBoxFor opens the secret box whose key sits next to the database file,
// or one that lives in memory for an in-memory database. Every integration that
// keeps a credential in the settings table uses it.
func secretBoxFor(db *storage.Database) (*SecretBox, error) {
	keyPath := ""
	var rows []struct{ File string }
	if err := db.DB().Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&rows).Error; err == nil && len(rows) == 1 && rows[0].File != "" {
		keyPath = filepath.Join(filepath.Dir(rows[0].File), "secrets.key")
	}
	return NewSecretBox(keyPath)
}

// readSetting reads one setting; the bool says whether it exists.
func readSetting(db *gorm.DB, key string) (string, bool, error) {
	var row models.Setting
	err := db.Where("key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	return row.Value, err == nil, err
}

func (s *UnifiService) get(key string) (string, bool, error) {
	return readSetting(s.db.DB(), key)
}

func (s *UnifiService) put(key, value string) error {
	return putSetting(s.db.DB(), s.repl, key, value)
}

// Status reports what is saved without revealing the key.
func (s *UnifiService) Status() (UnifiStatus, error) {
	u, _, err := s.get(settingUnifiURL)
	if err != nil {
		return UnifiStatus{}, err
	}
	k, _, err := s.get(settingUnifiKey)
	if err != nil {
		return UnifiStatus{}, err
	}
	ins, _, err := s.get(settingUnifiInsecure)
	if err != nil {
		return UnifiStatus{}, err
	}
	chg, _, err := s.get(settingUnifiChanges)
	if err != nil {
		return UnifiStatus{}, err
	}
	pin, _, err := s.get(settingUnifiPin)
	if err != nil {
		return UnifiStatus{}, err
	}
	st := UnifiStatus{URL: u, HasKey: k != "", InsecureTLS: ins == "true", Configured: u != "" && k != "", AllowChanges: chg == "true", Pinned: pin != "", Fingerprint: pin}
	switch {
	case strings.HasPrefix(u, "http://"):
		st.Warning = "This address is plain http: the API key is sent unencrypted. Use https if the console offers it."
	case st.InsecureTLS && pin == "":
		st.Warning = "The console's certificate is trusted on first use: the first connection remembers whatever certificate it sees, and later ones must match it. Compare the fingerprint shown after that connection with the one on the console's own certificate page."
	}
	return st, nil
}

// cleanUnifiURL accepts "192.168.1.1" or "https://192.168.1.1" and returns the
// origin only. Credentials and paths are refused.
func cleanUnifiURL(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", fmt.Errorf("%w: console address is required", ErrInvalidInput)
	}
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("%w: console address must be an http or https URL", ErrInvalidInput)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: address must not contain a username or password", ErrInvalidInput)
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		return "", fmt.Errorf("%w: give just the console address, without a path", ErrInvalidInput)
	}
	return u.Scheme + "://" + u.Host, nil
}

// Save stores the connection. The key is encrypted; leaving APIKey nil keeps the old one.
func (s *UnifiService) Save(in UnifiSettings) (UnifiStatus, error) {
	clean, err := cleanUnifiURL(in.URL)
	if err != nil {
		return UnifiStatus{}, err
	}
	// The saved key belongs to the console it was made for. A different address
	// needs the key typed again, or it would be sent to a host that never had it.
	oldURL, _, err := s.get(settingUnifiURL)
	if err != nil {
		return UnifiStatus{}, err
	}
	moved := oldURL != "" && oldURL != clean
	if moved && in.APIKey == nil {
		return UnifiStatus{}, fmt.Errorf("%w: the console address changed, so enter its API key again; the saved key is not sent to a different address", ErrInvalidInput)
	}
	// Check the whole request before anything is changed: a refused save must
	// leave the pin as it was.
	var sealed string
	if in.APIKey != nil {
		key := strings.TrimSpace(*in.APIKey)
		if key == "" || len(key) > 512 || strings.ContainsAny(key, "\r\n") {
			return UnifiStatus{}, fmt.Errorf("%w: API key is empty or invalid", ErrInvalidInput)
		}
		sealed, err = s.box.Seal(key)
		if err != nil {
			return UnifiStatus{}, err
		}
	}
	if moved || in.ForgetPin || !in.InsecureTLS {
		s.pinMu.Lock()
		err := deleteSettings(s.db.DB(), s.repl, settingUnifiPin)
		s.pinMu.Unlock()
		if err != nil {
			return UnifiStatus{}, err
		}
	}
	if in.APIKey != nil {
		if err := s.put(settingUnifiKey, sealed); err != nil {
			return UnifiStatus{}, err
		}
	}
	if err := s.put(settingUnifiURL, clean); err != nil {
		return UnifiStatus{}, err
	}
	if err := s.put(settingUnifiInsecure, strconv.FormatBool(in.InsecureTLS)); err != nil {
		return UnifiStatus{}, err
	}
	if in.AllowChanges != nil {
		if err := s.put(settingUnifiChanges, strconv.FormatBool(*in.AllowChanges)); err != nil {
			return UnifiStatus{}, err
		}
	}
	s.invalidate()
	return s.Status()
}

// Forget removes the saved connection and key.
func (s *UnifiService) Forget() error {
	err := deleteSettings(s.db.DB(), s.repl, settingUnifiURL, settingUnifiKey, settingUnifiInsecure, settingUnifiChanges, settingUnifiPin)
	s.invalidate()
	return err
}

func (s *UnifiService) invalidate() {
	s.mu.Lock()
	s.cached = nil
	s.mu.Unlock()
}

func (s *UnifiService) client() (*unifiClient, error) {
	st, err := s.Status()
	if err != nil {
		return nil, err
	}
	if !st.Configured {
		return nil, fmt.Errorf("%w: UniFi isn't set up yet", ErrNotFound)
	}
	sealed, _, err := s.get(settingUnifiKey)
	if err != nil {
		return nil, err
	}
	key, err := s.box.Open(sealed)
	if err != nil {
		return nil, fmt.Errorf("saved UniFi key can't be read, enter it again: %w", err)
	}
	pin, _, err := s.get(settingUnifiPin)
	if err != nil {
		return nil, err
	}
	return newUnifiClient(st.URL, key, st.InsecureTLS, pin, s.rememberPin), nil
}

// rememberPin stores the certificate seen at the first connection. Two
// connections racing at first use must not each store a different pin, so the
// first store wins and the other is checked against it. A pin that cannot be
// stored fails the connection: trusting whatever certificate comes next would
// be the hole pinning exists to close (for example on a replicated node that
// is not the leader).
func (s *UnifiService) rememberPin(fp string) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	cur, _, err := s.get(settingUnifiPin)
	if err != nil {
		return fmt.Errorf("could not read the saved certificate: %w", err)
	}
	if cur != "" {
		if !strings.EqualFold(cur, fp) {
			return errUnifiCertChanged
		}
		return nil
	}
	if err := s.put(settingUnifiPin, fp); err != nil {
		return fmt.Errorf("could not save the console's certificate, so the connection was not made: %w", err)
	}
	return nil
}

var errUnifiCertChanged = errors.New("the console's certificate is not the one saved for it; if it was replaced on purpose, save the connection again with forget_pin")

// Inventory reads devices and networks from the console, cached briefly so the
// map doesn't hit the console on every refresh. force skips the cache.
func (s *UnifiService) Inventory(ctx context.Context, force bool) (*UnifiInventory, error) {
	s.mu.Lock()
	if !force && s.cached != nil && time.Since(s.cachedAt) < unifiCacheTTL {
		inv := s.cached
		s.mu.Unlock()
		return inv, nil
	}
	s.mu.Unlock()
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	inv, err := c.inventory(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cached, s.cachedAt = inv, time.Now()
	s.mu.Unlock()
	return inv, nil
}

// unifiClient talks to UniFi's official local Network API with an API key.
type unifiClient struct {
	base string
	key  string
	http *http.Client
}

// newUnifiClient talks to the console. With insecure set (a self-signed
// console) the certificate chain is not checked, but the certificate itself is
// pinned: the first one seen is handed to remember, and any later connection
// must present the same one.
func newUnifiClient(base, key string, insecure bool, pin string, remember func(string) error) *unifiClient {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if insecure {
		cfg.InsecureSkipVerify = true //nolint:gosec // a self-signed console: its certificate is pinned below instead of chained
		cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the console presented no certificate")
			}
			sum := sha256.Sum256(raw[0])
			fp := hex.EncodeToString(sum[:])
			switch {
			case pin == "":
				if remember != nil {
					return remember(fp)
				}
			case !strings.EqualFold(pin, fp):
				return errUnifiCertChanged
			}
			return nil
		}
	}
	tr := &http.Transport{TLSClientConfig: cfg}
	return &unifiClient{
		base: base + unifiAPIPrefix,
		key:  key,
		http: &http.Client{Timeout: 8 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

type unifiPage struct {
	Offset     int               `json:"offset"`
	Count      int               `json:"count"`
	TotalCount int               `json:"totalCount"`
	Data       []json.RawMessage `json:"data"`
}

// list walks every page of a collection.
func (c *unifiClient) list(ctx context.Context, path string, each func(json.RawMessage) error) error {
	offset := 0
	for page := 0; page < unifiMaxPages; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%s?offset=%d&limit=%d", c.base, path, offset, unifiPageSize), nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-API-KEY", c.key)
		req.Header.Set("Accept", "application/json")
		res, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUnifiUnreachable, err)
		}
		body, rerr := io.ReadAll(io.LimitReader(res.Body, unifiMaxBody))
		res.Body.Close()
		switch {
		case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
			return ErrUnifiRejected
		case res.StatusCode != http.StatusOK:
			return fmt.Errorf("%w: console answered %d for %s", ErrUnifiUnreachable, res.StatusCode, path)
		case rerr != nil:
			return fmt.Errorf("%w: %v", ErrUnifiUnreachable, rerr)
		}
		var p unifiPage
		if err := json.Unmarshal(body, &p); err != nil {
			return fmt.Errorf("%w: unexpected answer for %s", ErrUnifiUnreachable, path)
		}
		for _, d := range p.Data {
			if err := each(d); err != nil {
				return err
			}
		}
		offset += len(p.Data)
		if len(p.Data) == 0 || offset >= p.TotalCount {
			return nil
		}
	}
	return nil
}

type unifiSiteWire struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type unifiDeviceWire struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Model    string   `json:"model"`
	MAC      string   `json:"macAddress"`
	IP       string   `json:"ipAddress"`
	State    string   `json:"state"`
	Features []string `json:"features"`
}
type unifiNetworkWire struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	VLANID     int    `json:"vlanId"`
	Management string `json:"management"`
	Enabled    bool   `json:"enabled"`
}

// site picks the site to work on: the one named Default, else the first.
func (c *unifiClient) site(ctx context.Context) (unifiSiteWire, error) {
	var sites []unifiSiteWire
	if err := c.list(ctx, "/v1/sites", func(r json.RawMessage) error {
		var s unifiSiteWire
		if err := json.Unmarshal(r, &s); err != nil {
			return err
		}
		sites = append(sites, s)
		return nil
	}); err != nil {
		return unifiSiteWire{}, err
	}
	if len(sites) == 0 {
		return unifiSiteWire{}, fmt.Errorf("%w: the console has no sites", ErrUnifiUnreachable)
	}
	site := sites[0]
	for _, s := range sites {
		if strings.EqualFold(s.Name, "default") {
			site = s
		}
	}
	return site, nil
}

func (c *unifiClient) inventory(ctx context.Context) (*UnifiInventory, error) {
	site, err := c.site(ctx)
	if err != nil {
		return nil, err
	}
	inv := &UnifiInventory{Site: site.Name, Devices: []UnifiDevice{}, Networks: []UnifiNetwork{}}
	if err := c.list(ctx, "/v1/sites/"+url.PathEscape(site.ID)+"/devices", func(r json.RawMessage) error {
		var d unifiDeviceWire
		if err := json.Unmarshal(r, &d); err != nil {
			return err
		}
		inv.Devices = append(inv.Devices, UnifiDevice{ID: d.ID, Name: d.Name, Model: d.Model, MAC: d.MAC, IP: d.IP, State: d.State, Features: d.Features, Kind: classifyUnifiDevice(d.Model, d.Features)})
		return nil
	}); err != nil {
		return nil, err
	}
	if err := c.list(ctx, "/v1/sites/"+url.PathEscape(site.ID)+"/networks", func(r json.RawMessage) error {
		var n unifiNetworkWire
		if err := json.Unmarshal(r, &n); err != nil {
			return err
		}
		inv.Networks = append(inv.Networks, UnifiNetwork(n))
		return nil
	}); err != nil {
		return nil, err
	}
	return inv, nil
}

// classifyUnifiDevice guesses router, switch or access point from the model and
// feature flags. Gateways are the UDM/UCG/UXG/UDR/USG families.
func classifyUnifiDevice(model string, features []string) string {
	m := strings.ToUpper(model)
	for _, p := range []string{"UDM", "UCG", "UXG", "UDR", "USG", "UDW"} {
		if strings.HasPrefix(m, p) {
			return "router"
		}
	}
	has := func(f string) bool {
		for _, x := range features {
			if strings.EqualFold(x, f) {
				return true
			}
		}
		return false
	}
	switch {
	case has("switching"):
		return "switch"
	case has("accessPoint"):
		return "ap"
	}
	return "switch"
}
