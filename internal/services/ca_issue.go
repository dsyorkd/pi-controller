package services

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// DefaultServiceCertTTL is how long a certificate for a service outside the
// fleet (Proxmox, TrueNAS, Grafana...) lasts unless the admin picks another.
const DefaultServiceCertTTL = 365 * 24 * time.Hour

// IssuedService is what an admin gets back from issuing a certificate for a
// service. KeyPEM is set only when the controller made the key, and it is
// returned once: nothing here stores or logs it.
type IssuedService struct {
	Request  *ca.Request
	CertPEM  string
	ChainPEM string // the certificate followed by the CA, which most products want as "the certificate"
	KeyPEM   string
}

// IssueForService makes a certificate for a service that is not in the fleet.
// The admin who asks is the approver, so the request is signed in the same step;
// it is recorded like any other request, so it shows in the list and its expiry
// can be watched. Without csrPEM the controller makes the key and returns it
// once; with one, only the certificate comes back and the key stays with the caller.
func (s *CAService) IssueForService(label string, names, ips []string, ttl time.Duration, csrPEM []byte, by string) (*IssuedService, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, fmt.Errorf("%w: say what the certificate is for", ErrInvalidInput)
	}
	if ttl == 0 {
		ttl = DefaultServiceCertTTL
	}
	var keyPEM []byte
	if len(csrPEM) == 0 {
		key, err := ca.NewKey()
		if err != nil {
			return nil, err
		}
		if keyPEM, err = ca.KeyPEM(key); err != nil {
			return nil, err
		}
		if csrPEM, err = ca.NewCSR(key, label); err != nil {
			return nil, err
		}
	}
	req, err := s.Submit(csrPEM, label, names, ips, ca.UsageServer)
	if err != nil {
		return nil, err
	}
	signed, err := s.Approve(req.ID, by, ttl)
	if err != nil {
		// A request that cannot be signed (a name outside the CA's limits, say) must not wait in the queue.
		_, _ = s.Deny(req.ID, by, "could not be issued: "+err.Error())
		if errors.Is(err, ErrInvalidInput) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	root, err := s.Get()
	if err != nil {
		return nil, err
	}
	out := &IssuedService{Request: signed, CertPEM: signed.Cert, KeyPEM: string(keyPEM)}
	out.ChainPEM = signed.Cert + string(root.ChainPEM())
	return out, nil
}

// IssuedCert is one signed certificate, for the expiry list.
type IssuedCert struct {
	ID       string    `json:"id"`
	Label    string    `json:"label"`
	Names    []string  `json:"names"`
	IPs      []string  `json:"ips"`
	Serial   string    `json:"serial"`
	NotAfter time.Time `json:"not_after"`
	DaysLeft int       `json:"days_left"`
	IssuedBy string    `json:"issued_by,omitempty"`
}

// ExpiryWarningDays is when the list starts to flag a certificate.
const ExpiryWarningDays = 30

// IssuedCerts lists every certificate the CA signed that is still on record,
// soonest to expire first. It reads only the public certificates.
func (s *CAService) IssuedCerts(now time.Time) ([]IssuedCert, error) {
	rs, err := s.Requests()
	if err != nil {
		return nil, err
	}
	out := []IssuedCert{} // never nil: the page reads the list as JSON, where nil would be null
	for _, r := range rs {
		if r.State != ca.StateApproved || r.Cert == "" {
			continue
		}
		blk, _ := pem.Decode([]byte(r.Cert))
		if blk == nil {
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			continue
		}
		out = append(out, IssuedCert{
			ID: r.ID, Label: r.Label, Names: r.Names, IPs: r.IPs,
			Serial: c.SerialNumber.Text(16), NotAfter: c.NotAfter.UTC(),
			DaysLeft: int(c.NotAfter.Sub(now).Hours() / 24), IssuedBy: r.DecidedBy,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NotAfter.Before(out[j].NotAfter) })
	return out, nil
}
