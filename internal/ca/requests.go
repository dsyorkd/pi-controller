package ca

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Request states.
const (
	StatePending  = "pending"
	StateApproved = "approved"
	StateDenied   = "denied"
)

// Request is a certificate signing request waiting for an admin.
type Request struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Names     []string  `json:"names"`
	IPs       []string  `json:"ips"`
	Usage     Usage     `json:"usage"`
	CSR       string    `json:"-"`
	State     string    `json:"state"`
	Cert      string    `json:"cert,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	DecidedAt time.Time `json:"decided_at,omitempty"`
	DecidedBy string    `json:"decided_by,omitempty"`
}

// Store persists requests. The fleet replicated store can implement it.
type Store interface {
	Put(r *Request) error
	Get(id string) (*Request, error)
	List() ([]*Request, error)
}

// ErrNotFound is returned for unknown request ids.
var ErrNotFound = errors.New("ca: request not found")

// MemStore is an in-memory Store.
type MemStore struct {
	mu sync.Mutex
	m  map[string]*Request
}

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore { return &MemStore{m: map[string]*Request{}} }

// Put stores a copy of r.
func (s *MemStore) Put(r *Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	s.m[r.ID] = &cp
	return nil
}

// Get returns a copy of the request.
func (s *MemStore) Get(id string) (*Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *r
	return &cp, nil
}

// List returns all requests.
func (s *MemStore) List() ([]*Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Request, 0, len(s.m))
	for _, r := range s.m {
		cp := *r
		out = append(out, &cp)
	}
	return out, nil
}

// Approvals runs the request and approval flow in front of a CA.
type Approvals struct {
	CA    *CA
	Store Store
}

// Submit records a request. The names and IPs are what the requester asks for;
// the approver may only approve them as they are.
func (a *Approvals) Submit(csrPEM []byte, label string, names, ips []string, usage Usage) (*Request, error) {
	if _, err := ParseCSR(csrPEM); err != nil {
		return nil, err
	}
	if _, err := parseIPs(ips); err != nil {
		return nil, err
	}
	if len(names)+len(ips) == 0 {
		return nil, errors.New("ca: at least one name or IP is required")
	}
	if _, err := extUsages(usage); err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	r := &Request{ID: id, Label: label, Names: names, IPs: ips, Usage: usage, CSR: string(csrPEM), State: StatePending, CreatedAt: time.Now().UTC()}
	if err := a.Store.Put(r); err != nil {
		return nil, err
	}
	return r, nil
}

// decideMu makes deciding a request one step: without it two admins deciding
// the same request together could both pass the "still pending" check, and a
// certificate could be issued for a request that was recorded as denied.
var decideMu sync.Mutex

// Approve signs a pending request.
func (a *Approvals) Approve(id, by string, ttl time.Duration) (*Request, error) {
	decideMu.Lock()
	defer decideMu.Unlock()
	r, err := a.pending(id)
	if err != nil {
		return nil, err
	}
	ips, err := parseIPs(r.IPs)
	if err != nil {
		return nil, err
	}
	cert, err := a.CA.Sign([]byte(r.CSR), SignOptions{Names: r.Names, IPs: ips, TTL: ttl, Usage: r.Usage})
	if err != nil {
		return nil, err
	}
	r.State, r.Cert, r.DecidedBy, r.DecidedAt = StateApproved, string(cert), by, time.Now().UTC()
	return r, a.Store.Put(r)
}

// Deny rejects a pending request.
func (a *Approvals) Deny(id, by, reason string) (*Request, error) {
	decideMu.Lock()
	defer decideMu.Unlock()
	r, err := a.pending(id)
	if err != nil {
		return nil, err
	}
	r.State, r.Reason, r.DecidedBy, r.DecidedAt = StateDenied, reason, by, time.Now().UTC()
	return r, a.Store.Put(r)
}

func (a *Approvals) pending(id string) (*Request, error) {
	r, err := a.Store.Get(id)
	if err != nil {
		return nil, err
	}
	if r.State != StatePending {
		return nil, fmt.Errorf("ca: request is already %s", r.State)
	}
	return r, nil
}

func parseIPs(in []string) ([]net.IP, error) {
	out := make([]net.IP, 0, len(in))
	for _, s := range in {
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, fmt.Errorf("ca: bad IP %q", s)
		}
		out = append(out, ip)
	}
	return out, nil
}
