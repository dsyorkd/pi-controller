package services

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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
	// caDecidePrefix names the lease that lets one node at a time decide a request.
	caDecidePrefix = "ca.decide."
	caRootSetting  = "ca.root" // the root CA, sealed with the fleet secret
)

// CAService is the fleet's certificate authority and its approval queue. The
// root key lives in the data directory; requests are shared settings, so they
// follow the fleet's replication once it is on.
type CAService struct {
	replication
	db  *storage.Database
	dir string

	mu         sync.Mutex // guards ca, remote, and serialises Init
	remote     RemoteCaller
	health     func(id string) HolderHealth
	rootLimits func() (ca.Constraints, error)
	ca         *ca.CA
	secretMu   sync.RWMutex
	secret     []byte
	legacy     [][]byte
	warn       func(msg string, err error)
	notify     Notify
	bg         stopper
	holder     *holderState // set when holder keys are on (see ca_holder.go)
	// joiner is set on a node that must never make a root of its own: with a
	// shared fleet it takes the fleet's, and until that arrives it has none.
	joiner bool
	// onStolen runs when a stolen-key replacement starts (see ca_replace.go).
	onStolen func() (int, error)
	// retireCheck lists what still depends on the old root when it is about to be retired.
	retireCheck func() ([]string, error)
}

// SetJoiner marks this node as one that joins an existing fleet's CA rather than
// starting one. Only the first node of a fleet creates the root.
func (s *CAService) SetJoiner(joiner bool) {
	s.mu.Lock()
	s.joiner = joiner
	s.mu.Unlock()
}

// SetSealingSecret makes the CA shared across the fleet: the root is sealed with
// this secret (the fleet secret) and stored as a shared setting, so every serving
// node can load it, and Init on another node adopts it instead of making a second
// root. Without it the CA stays on this node.
//
// legacy are earlier secrets the root may still be sealed under. A root opened
// with one is sealed again with the current secret.
func (s *CAService) SetSealingSecret(secret []byte, legacy ...[]byte) {
	s.secretMu.Lock()
	s.secret = append([]byte(nil), secret...)
	s.legacy = legacy
	s.secretMu.Unlock()
}

// importRoot opens a sealed root, trying the current secret first and then the
// earlier ones. When an earlier one worked it seals the root again.
func (s *CAService) importRoot(blob []byte) (*ca.CA, error) {
	c, err := ca.Import(blob, s.sealingSecret())
	if err == nil {
		return c, nil
	}
	s.secretMu.RLock()
	legacy := s.legacy
	s.secretMu.RUnlock()
	for _, old := range legacy {
		if c, lerr := ca.Import(blob, old); lerr == nil {
			s.resealRoot(c)
			return c, nil
		}
	}
	return nil, err
}

// resealRoot is best effort and reports a failure through the warn function:
// the root still opens with the old secret and is sealed again the next time
// it is adopted.
func (s *CAService) resealRoot(c *ca.CA) {
	blob, err := c.Export(s.sealingSecret())
	if err == nil {
		err = putSetting(s.db.DB(), s.repl, caRootSetting, base64.StdEncoding.EncodeToString(blob))
	}
	if err != nil && s.warn != nil {
		s.warn("Could not seal the fleet's CA again under the new key; it still opens with the old one", err)
	}
}

// SetWarn sets where problems that do not stop the service are reported.
func (s *CAService) SetWarn(warn func(msg string, err error)) { s.warn = warn }

// NewCAService creates the service. dir is where the CA key and certificate
// are kept. Nothing is created until the CA is first used.
func NewCAService(db *storage.Database, dir string) *CAService {
	return &CAService{db: db, dir: filepath.Join(dir, "ca")}
}

// Ready reports whether there is a CA this node has or can load.
func (s *CAService) Ready() bool {
	if s.holderMode() != nil {
		return s.IsHolder()
	}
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

// ResealShared writes the shared root again under the current sealing secret when it is still sealed under an older one.
// It does nothing when the root is not shared or is kept per holder. Calling it again changes nothing.
func (s *CAService) ResealShared() error {
	blob, ok := s.sharedRoot()
	if !ok {
		return nil
	}
	if _, err := s.importRoot(blob); err != nil {
		return err
	}
	again, ok := s.sharedRoot()
	if !ok {
		return nil
	}
	if _, err := ca.Import(again, s.sealingSecret()); err != nil {
		return fmt.Errorf("the fleet's CA is still sealed under an older secret: %w", err)
	}
	return nil
}

// adoptShared loads the shared root and keeps a copy in the data directory.
func (s *CAService) adoptShared() (*ca.CA, error) {
	blob, ok := s.sharedRoot()
	if !ok {
		return nil, nil
	}
	c, err := s.importRoot(blob)
	if err != nil {
		return nil, fmt.Errorf("the fleet's CA could not be opened (is this node's fleet secret the same?): %w", err)
	}
	if err := c.Save(s.dir); err != nil {
		return nil, err
	}
	return c, nil
}

// checkSameRoot fails when this node holds a root that is not the fleet's, which
// would leave two roots signing for one fleet.
func (s *CAService) checkSameRoot(local *ca.CA) error {
	blob, ok := s.sharedRoot()
	if !ok {
		return nil
	}
	shared, err := s.importRoot(blob)
	if err != nil {
		return fmt.Errorf("the fleet's CA could not be opened (is this node's fleet secret the same?): %w", err)
	}
	if shared.Fingerprint() != local.Fingerprint() {
		return fmt.Errorf("this node has a CA of its own (%s) that is not the fleet's (%s): move %s aside so the node can adopt the fleet's",
			local.Fingerprint(), shared.Fingerprint(), s.dir)
	}
	return nil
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
	if c, err := s.switchedRoot(); c != nil || err != nil {
		return c, err
	}
	if h := s.holder; h != nil {
		return s.loadOrCreateHolder(h, commonName)
	}
	if s.fleetUsesHolders() {
		// This fleet keeps its root on holder nodes. Without the setting this node
		// would take the old, fleet-secret path: make a root of its own and publish
		// it over the fleet's, or write the old sealed copy back.
		return nil, ErrHolderFleet
	}
	if ca.Exists(s.dir) {
		c, err := ca.Load(s.dir)
		if err != nil {
			return nil, err
		}
		if err := s.checkSameRoot(c); err != nil {
			return nil, err
		}
		if s.joiner {
			return c, nil // never publish a root from a node that joined
		}
		return c, s.publish(c)
	}
	if c, err := s.adoptShared(); c != nil || err != nil {
		return c, err
	}
	if s.joiner {
		return nil, ErrNotFound // the fleet's root has not reached this node yet
	}
	limits, err := s.newRootConstraints()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	c, err := ca.NewConstrained(s.dir, commonName, limits)
	if err != nil {
		return nil, err
	}
	return c, s.publish(c)
}

// Get returns the loaded CA, or ErrNotFound when none has been created.
func (s *CAService) Get() (*ca.CA, error) {
	if !s.Ready() {
		if s.holderMode() != nil {
			if _, shared := s.SharedRootCertPEM(); shared {
				return nil, s.notHolderError()
			}
		}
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
	s.purgeDecided()
	return r, nil
}

// decideLease takes the fleet-wide lease for deciding one request. On a fleet two
// nodes could otherwise both see it pending and both decide it, the last write
// winning, so a certificate could be issued for a request recorded as denied.
// The lease goes through the log, so the node that gets it has already applied
// whatever the earlier holder wrote. The returned func gives it up again.
func (s *CAService) decideLease(id string) (func(), error) {
	key := caDecidePrefix + id
	if err := claimLease(s.repl, key, processOwner, caDecideTTL); err != nil {
		if errors.Is(err, ErrClaimed) {
			return nil, fmt.Errorf("%w: another node is deciding this request right now; try again in a moment", ErrConflict)
		}
		return nil, err
	}
	return func() { _ = claimLease(s.repl, key, processOwner, 0) }, nil
}

// Approve signs a pending request.
func (s *CAService) Approve(id, by string, ttl time.Duration) (*ca.Request, error) {
	a, err := s.approvals()
	if err != nil {
		return nil, err
	}
	release, err := s.decideLease(id)
	if err != nil {
		return nil, err
	}
	defer release()
	return mapCAErr(a.Approve(id, by, ttl))
}

// Deny rejects a pending request.
func (s *CAService) Deny(id, by, reason string) (*ca.Request, error) {
	a, err := s.approvals()
	if err != nil {
		return nil, err
	}
	release, err := s.decideLease(id)
	if err != nil {
		return nil, err
	}
	defer release()
	return mapCAErr(a.Deny(id, by, reason))
}

// purgeDecided removes requests that are no longer needed, so they do not pile up
// in the shared settings. A denied request goes caRequestKeep after it was
// decided. An approved one is the only record of who approved a certificate and
// of its serial, so it is kept until the certificate has expired; when the expiry
// cannot be read, it is kept. Failures are not worth failing a request for: the
// next one tries again.
func (s *CAService) purgeDecided() {
	list, err := caStore{s}.List()
	if err != nil {
		return
	}
	var old []string
	for _, r := range list {
		if purgeable(r, time.Now()) {
			old = append(old, caRequestPrefix+r.ID)
		}
	}
	if len(old) > 0 {
		_ = deleteSettings(s.db.DB(), s.repl, old...)
	}
}

// purgeable says whether a request's record may be dropped at now.
func purgeable(r *ca.Request, now time.Time) bool {
	switch r.State {
	case ca.StateDenied:
		return !r.DecidedAt.IsZero() && now.Sub(r.DecidedAt) > caRequestKeep
	case ca.StateApproved:
		block, _ := pem.Decode([]byte(r.Cert))
		if block == nil {
			return false
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		return err == nil && now.After(cert.NotAfter)
	}
	return false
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

// How long a denied request is kept after it was decided.
var (
	caDecideTTL   = 2 * time.Minute
	caRequestKeep = 30 * 24 * time.Hour
)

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

// SetRootConstraints says what a root made by this service may sign. It is asked
// when the root is made and not again: a root's limits cannot be changed.
func (s *CAService) SetRootConstraints(f func() (ca.Constraints, error)) {
	s.mu.Lock()
	s.rootLimits = f
	s.mu.Unlock()
}

// newRootConstraints is called by Init, which already holds s.mu. A bad setting
// stops the root being made: it must not be made with limits nobody asked for.
func (s *CAService) newRootConstraints() (ca.Constraints, error) {
	if f := s.rootLimits; f != nil {
		return f()
	}
	return ca.DefaultConstraints(), nil
}
