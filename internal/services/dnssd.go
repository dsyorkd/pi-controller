package services

import (
	"fmt"
	"strings"
	"sync"

	"github.com/miekg/dns"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	settingDNSSDDomain = "dnssd.domain"
	settingDNSSDServe  = "dnssd.serve"
)

// DNSSDSettings is the fleet-wide DNS-SD choice: which domain nodes are listed
// under and whether serving nodes answer DNS for it. It is a shared setting, so
// every serving node follows it without a restart or a config edit.
type DNSSDSettings struct {
	Domain string `json:"domain"`
	Serve  bool   `json:"serve"`
}

// DNSSDRuntime is what this node is doing about those settings right now.
type DNSSDRuntime struct {
	Running   bool     `json:"running"`
	Listening []string `json:"listening"`
	Error     string   `json:"error,omitempty"`
}

// DNSSDService stores the settings and holds this node's runtime state, which
// the controller's reconciler updates and the API reports.
type DNSSDService struct {
	replication
	db *storage.Database

	mu      sync.Mutex
	runtime DNSSDRuntime
}

// NewDNSSDService creates the service.
func NewDNSSDService(db *storage.Database) *DNSSDService { return &DNSSDService{db: db} }

func (s *DNSSDService) get(key string) (string, error) {
	var rows []models.Setting
	if err := s.db.DB().Where("key = ?", key).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0].Value, nil
}

// Get returns the saved settings; the zero value means "not set up".
func (s *DNSSDService) Get() (DNSSDSettings, error) {
	d, err := s.get(settingDNSSDDomain)
	if err != nil {
		return DNSSDSettings{}, err
	}
	sv, err := s.get(settingDNSSDServe)
	if err != nil {
		return DNSSDSettings{}, err
	}
	return DNSSDSettings{Domain: d, Serve: sv == "true"}, nil
}

// ValidateDNSSDDomain checks a fleet domain: two or more plain labels, and not
// ".local", which belongs to mDNS.
func ValidateDNSSDDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	labels := strings.Split(d, ".")
	if d == "" || len(d) > 120 || len(labels) < 2 {
		return "", fmt.Errorf("%w: use a domain with at least two parts, for example fleet.home.arpa", ErrInvalidInput)
	}
	if labels[len(labels)-1] == "local" {
		return "", fmt.Errorf("%w: .local is for mDNS; use something like fleet.home.arpa", ErrInvalidInput)
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			return "", fmt.Errorf("%w: %q is not a valid domain", ErrInvalidInput, raw)
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return "", fmt.Errorf("%w: %q is not a valid domain", ErrInvalidInput, raw)
			}
		}
	}
	if _, ok := dns.IsDomainName(d); !ok {
		return "", fmt.Errorf("%w: %q is not a valid domain", ErrInvalidInput, raw)
	}
	return d, nil
}

// Set saves the settings. Serving needs a domain.
func (s *DNSSDService) Set(in DNSSDSettings) (DNSSDSettings, error) {
	d, err := ValidateDNSSDDomain(in.Domain)
	if err != nil {
		return DNSSDSettings{}, err
	}
	if err := putSetting(s.db.DB(), s.repl, settingDNSSDDomain, d); err != nil {
		return DNSSDSettings{}, err
	}
	if err := putSetting(s.db.DB(), s.repl, settingDNSSDServe, fmt.Sprint(in.Serve)); err != nil {
		return DNSSDSettings{}, err
	}
	return DNSSDSettings{Domain: d, Serve: in.Serve}, nil
}

// SetRuntime records what this node is doing; the reconciler calls it.
func (s *DNSSDService) SetRuntime(r DNSSDRuntime) {
	s.mu.Lock()
	s.runtime = r
	s.mu.Unlock()
}

// Runtime reports what this node is doing about the settings.
func (s *DNSSDService) Runtime() DNSSDRuntime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtime
}
