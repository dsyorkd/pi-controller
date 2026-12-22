package services

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	caRequestPrefix = "ca.request."
	caRootSetting   = "ca.root" // the root CA, sealed with the fleet secret
)

// CAService is the fleet's certificate authority and its approval queue. The
// root key lives in the data directory; requests are shared settings, so they
// follow the fleet's replication once it is on.
type CAService struct {
	replication
	db  *storage.Database
	dir string

	mu       sync.Mutex // guards ca, and serialises Init
	ca       *ca.CA
	secretMu sync.RWMutex
	secret   []byte
}

// SetSealingSecret makes the CA shared across the fleet: the root is sealed with
// this secret (the fleet secret) and stored as a shared setting, so every serving
// node can load it, and Init on another node adopts it instead of making a second
// root. Without it the CA stays on this node.
func (s *CAService) SetSealingSecret(secret []byte) {
	s.secretMu.Lock()
	s.secret = append([]byte(nil), secret...)
	s.secretMu.Unlock()
}

// NewCAService creates the service. dir is where the CA key and certificate
// are kept. Nothing is created until the CA is first used.
func NewCAService(db *storage.Database, dir string) *CAService {
	return &CAService{db: db, dir: filepath.Join(dir, "ca")}
}

// Ready reports whether there is a CA this node has or can load.
func (s *CAService) Ready() bool {
	if ca.Exists(s.dir) {
		return true
	}
	_, ok := s.sharedRoot()
	return ok
}

// sharedRoot returns the sealed root from the shared settings, if there is one
// and this node can open it.
func (s *CAService) sealingSecret() []byte {
	s.secretMu.RLock()
	defer s.secretMu.RUnlock()
	return s.secret
}

func (s *CAService) sharedRoot() ([]byte, bool) {
	if len(s.sealingSecret()) == 0 {
		return nil, false
	}
	var rows []models.Setting
	if err := s.db.DB().Where("key = ?", caRootSetting).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil, false
	}
	blob, err := base64.StdEncoding.DecodeString(rows[0].Value)
	return blob, err == nil
}

// adoptShared loads the shared root and keeps a copy in the data directory.
func (s *CAService) adoptShared() (*ca.CA, error) {
	blob, ok := s.sharedRoot()
	if !ok {
		return nil, nil
	}
	c, err := ca.Import(blob, s.sealingSecret())
	if err != nil {
		return nil, fmt.Errorf("the fleet's CA could not be opened (is this node's fleet secret the same?): %w", err)
	}
	if err := c.Save(s.dir); err != nil {
		return nil, err
	}
	return c, nil
}

// publish stores the sealed root as a shared setting when sharing is on and none is there yet.
func (s *CAService) publish(c *ca.CA) error {
	secret := s.sealingSecret()
	if len(secret) == 0 {
		return nil
	}
	if _, ok := s.sharedRoot(); ok {
		return nil
	}
	blob, err := c.Export(secret)
	if err != nil {
		return err
	}
	return putSetting(s.db.DB(), s.repl, caRootSetting, base64.StdEncoding.EncodeToString(blob))
}

// Init creates the CA if there is none yet and returns it.
func (s *CAService) Init(commonName string) (*ca.CA, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ca != nil {
		return s.ca, nil
	}
	c, err := s.loadOrCreate(commonName)
	if err != nil {
		return nil, err
	}
	s.ca = c
	return c, nil
}

func (s *CAService) loadOrCreate(commonName string) (*ca.CA, error) {
	if ca.Exists(s.dir) {
		c, err := ca.Load(s.dir)
		if err != nil {
			return nil, err
		}
		return c, s.publish(c)
	}
	if c, err := s.adoptShared(); c != nil || err != nil {
		return c, err
	}
	c, err := ca.New(s.dir, commonName)
	if err != nil {
		return nil, err
	}
	return c, s.publish(c)
}

// Get returns the loaded CA, or ErrNotFound when none has been created.
func (s *CAService) Get() (*ca.CA, error) {
	if !s.Ready() {
		return nil, ErrNotFound
	}
	return s.Init("")
}

func (s *CAService) approvals() (*ca.Approvals, error) {
	c, err := s.Get()
	if err != nil {
		return nil, err
	}
	return &ca.Approvals{CA: c, Store: caStore{s}}, nil
}

// Submit records a signing request for an admin to decide.
func (s *CAService) Submit(csrPEM []byte, label string, names, ips []string, usage ca.Usage) (*ca.Request, error) {
	a, err := s.approvals()
	if err != nil {
		return nil, err
	}
	r, err := a.Submit(csrPEM, label, names, ips, usage)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return r, nil
}

// Approve signs a pending request.
func (s *CAService) Approve(id, by string, ttl time.Duration) (*ca.Request, error) {
	a, err := s.approvals()
	if err != nil {
		return nil, err
	}
	return mapCAErr(a.Approve(id, by, ttl))
}

// Deny rejects a pending request.
func (s *CAService) Deny(id, by, reason string) (*ca.Request, error) {
	a, err := s.approvals()
	if err != nil {
		return nil, err
	}
	return mapCAErr(a.Deny(id, by, reason))
}

// Request returns one request.
func (s *CAService) Request(id string) (*ca.Request, error) {
	r, err := caStore{s}.Get(id)
	return r, mapCANotFound(err)
}

// Requests lists requests, newest first.
func (s *CAService) Requests() ([]*ca.Request, error) {
	out, err := caStore{s}.List()
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	return out, nil
}

func mapCAErr(r *ca.Request, err error) (*ca.Request, error) {
	if err == nil {
		return r, nil
	}
	if errors.Is(err, ca.ErrNotFound) {
		return nil, ErrNotFound
	}
	return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
}

func mapCANotFound(err error) error {
	if errors.Is(err, ca.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// storedRequest is a request as kept in a setting; Request hides the CSR from JSON.
type storedRequest struct {
	ca.Request
	CSRPEM string `json:"csr"`
}

// caStore keeps requests as shared settings, so they replicate with the fleet.
type caStore struct{ s *CAService }

func (c caStore) Put(r *ca.Request) error {
	b, err := json.Marshal(storedRequest{Request: *r, CSRPEM: r.CSR})
	if err != nil {
		return err
	}
	return putSetting(c.s.db.DB(), c.s.repl, caRequestPrefix+r.ID, string(b))
}

func decodeRequest(v string) (*ca.Request, error) {
	var sr storedRequest
	if err := json.Unmarshal([]byte(v), &sr); err != nil {
		return nil, err
	}
	sr.Request.CSR = sr.CSRPEM
	return &sr.Request, nil
}

func (c caStore) Get(id string) (*ca.Request, error) {
	var rows []models.Setting
	if err := c.s.db.DB().Where("key = ?", caRequestPrefix+id).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ca.ErrNotFound
	}
	return decodeRequest(rows[0].Value)
}

func (c caStore) List() ([]*ca.Request, error) {
	var rows []models.Setting
	if err := c.s.db.DB().Where("key LIKE ?", caRequestPrefix+"%").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*ca.Request, 0, len(rows))
	for _, row := range rows {
		r, err := decodeRequest(row.Value)
		if err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}
