package ca

import "sync"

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
