package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// Replacing the root of the certificate authority, on a controller that keeps its own root (no fleet shares it). The
// design is docs in /mnt/project-files/ca-distribution/f050-replace-the-root-design.md; this is its first part: a second
// root made beside the first, handed out for devices to trust, and nothing switched yet.

// caReplaceSetting records a replacement that is under way. It holds no key: the new root's key is a file in the data
// directory, like the current one's.
const caReplaceSetting = "ca.replace"

// ReplaceMode says why the root is being replaced.
type ReplaceMode string

const (
	// ReplacePlanned is a replacement of a root whose key is safe: the old root keeps working until it is retired.
	ReplacePlanned ReplaceMode = "planned"
	// ReplaceStolen is a replacement after the key was stolen or may have been: faster, and never widens the limits.
	ReplaceStolen ReplaceMode = "stolen"
)

// ReplacePhase is how far a replacement has got.
type ReplacePhase string

const (
	// ReplacePrepared is the first phase: the new root exists and can be trusted, and nothing is signed with it yet.
	ReplacePrepared ReplacePhase = "prepared"
	// ReplaceSwitched is the second: the new root signs. The old root's certificate is still handed out so devices that
	// have not moved yet can be found, and its key is still on this machine until the old root is retired.
	ReplaceSwitched ReplacePhase = "switched"
	// ReplaceRetiring is the last, short one: the old root's key is being replaced by the new root's in the data
	// directory. A restart finishes it.
	ReplaceRetiring ReplacePhase = "retiring"
)

// caReplacedPrefix names the record kept after a replacement is finished: who, when, both fingerprints. No key.
const caReplacedPrefix = "ca.replaced."

// ReplaceState is the record of a replacement under way.
type ReplaceState struct {
	Mode           ReplaceMode  `json:"mode"`
	Phase          ReplacePhase `json:"phase"`
	StartedAt      time.Time    `json:"started_at"`
	By             string       `json:"by"`
	OldFingerprint string       `json:"old_fingerprint"`
	NewFingerprint string       `json:"new_fingerprint"`
	SwitchedAt     time.Time    `json:"switched_at,omitempty"`
	SwitchedBy     string       `json:"switched_by,omitempty"`
	// TokensRemoved is how many unused join tokens a stolen-key replacement invalidated when it started.
	TokensRemoved int `json:"tokens_removed,omitempty"`
}

// ErrReplaceShared answers an attempt to replace a root that a fleet shares: that part is not built.
var ErrReplaceShared = fmt.Errorf("%w: this controller shares its root with a fleet (shared secrets or holder keys are on); replacing a shared root is not built yet", ErrConflict)

// ErrReplaceUnderWay answers a second replacement while one is under way.
var ErrReplaceUnderWay = fmt.Errorf("%w: a replacement of the root is already under way", ErrConflict)

// ErrNoReplacement answers a question about a replacement when none is under way.
var ErrNoReplacement = fmt.Errorf("%w: no replacement of the root is under way", ErrNotFound)

// standalone says whether this controller keeps its root to itself: no fleet secret seals it for other nodes and no
// holder keys are on.
func (s *CAService) standalone() bool {
	return s.holder == nil && len(s.sealingSecret()) == 0 && !s.fleetUsesHolders()
}

func (s *CAService) nextDir() string { return filepath.Join(s.dir, "next") }

// SetOnStolenStart sets what runs when a stolen-key replacement starts, before anything else changes: it invalidates
// the join tokens nobody has used yet, because the thief may have read them. It returns how many it removed.
func (s *CAService) SetOnStolenStart(f func() (int, error)) {
	s.mu.Lock()
	s.onStolen = f
	s.mu.Unlock()
}

// ReplaceStatus returns the replacement under way, or nil.
func (s *CAService) ReplaceStatus() (*ReplaceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replaceState()
}

func (s *CAService) replaceState() (*ReplaceState, error) {
	var rows []models.Setting
	if err := s.db.DB().Where("key = ?", caReplaceSetting).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var st ReplaceState
	if err := json.Unmarshal([]byte(rows[0].Value), &st); err != nil {
		return nil, fmt.Errorf("the record of the root's replacement is damaged: %w", err)
	}
	return &st, nil
}

func (s *CAService) saveReplaceState(st *ReplaceState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return putSetting(s.db.DB(), s.repl, caReplaceSetting, string(b))
}

// StartReplacement makes a new root beside the current one. The new root has the current root's limits, or the default
// limits when the current root has none: it is never wider. Nothing is signed with it and nothing else changes; a
// stolen-key replacement also invalidates the join tokens not used yet. The old root keeps signing.
func (s *CAService) StartReplacement(by string, mode ReplaceMode) (*ReplaceState, error) {
	if mode != ReplacePlanned && mode != ReplaceStolen {
		return nil, fmt.Errorf("%w: mode must be %q or %q", ErrInvalidInput, ReplacePlanned, ReplaceStolen)
	}
	if _, err := s.Get(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.standalone() {
		return nil, ErrReplaceShared
	}
	if st, err := s.replaceState(); err != nil {
		return nil, err
	} else if st != nil {
		return nil, ErrReplaceUnderWay
	}
	old := s.ca
	limits := old.Constraints()
	if !limits.Limited() {
		var err error
		if limits, err = s.newRootConstraints(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
	}
	removed := 0
	if mode == ReplaceStolen && s.onStolen != nil {
		n, err := s.onStolen()
		if err != nil {
			return nil, fmt.Errorf("the unused join tokens could not be invalidated, so nothing was started: %w", err)
		}
		removed = n
	}
	if err := os.RemoveAll(s.nextDir()); err != nil { // leftovers of an attempt that never recorded itself
		return nil, err
	}
	name := strings.TrimSpace(old.Subject())
	next, err := ca.NewConstrained(s.nextDir(), name+" "+time.Now().UTC().Format("2006-01-02"), limits)
	if err != nil {
		return nil, err
	}
	st := &ReplaceState{
		Mode: mode, Phase: ReplacePrepared, StartedAt: time.Now().UTC(), By: by,
		OldFingerprint: old.Fingerprint(), NewFingerprint: next.Fingerprint(), TokensRemoved: removed,
	}
	if err := s.saveReplaceState(st); err != nil {
		_ = os.RemoveAll(s.nextDir())
		return nil, err
	}
	return st, nil
}

// AbortReplacement drops the new root. It is possible only while nothing has been signed with it.
func (s *CAService) AbortReplacement() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.replaceState()
	if err != nil {
		return err
	}
	if st == nil {
		return ErrNoReplacement
	}
	if st.Phase != ReplacePrepared {
		return fmt.Errorf("%w: the new root has already started signing; it can no longer be dropped", ErrConflict)
	}
	// The record goes first: with the record gone a leftover directory is just ignored and removed by the next start.
	if err := deleteSettings(s.db.DB(), s.repl, caReplaceSetting); err != nil {
		return err
	}
	return os.RemoveAll(s.nextDir())
}

// NextRoot returns the new root while a replacement is under way (its certificate is public; the key stays here).
func (s *CAService) NextRoot() (*ca.CA, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.replaceState()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNoReplacement
	}
	return s.loadNext(st)
}

// loadNext opens the new root's files and checks they are the ones the record names.
func (s *CAService) loadNext(st *ReplaceState) (*ca.CA, error) {
	c, err := ca.Load(s.nextDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the new root's files are missing: %w", err)
		}
		return nil, err
	}
	if c.Fingerprint() != st.NewFingerprint {
		return nil, errors.New("the new root's files do not match the record of the replacement")
	}
	return c, nil
}

// loadOld opens the old root's files (they stay in the data directory until the old root is retired).
func (s *CAService) loadOld(st *ReplaceState) (*ca.CA, error) {
	c, err := ca.Load(s.dir)
	if err != nil {
		return nil, fmt.Errorf("the old root's files could not be read: %w", err)
	}
	if c.Fingerprint() != st.OldFingerprint {
		return nil, errors.New("the old root's files do not match the record of the replacement")
	}
	return c, nil
}

// ReplacementRoots returns the old and the new root while a replacement is under way, whichever of them signs now.
func (s *CAService) ReplacementRoots() (oldRoot, newRoot *ca.CA, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.replaceState()
	if err != nil {
		return nil, nil, err
	}
	if st == nil {
		return nil, nil, ErrNoReplacement
	}
	if oldRoot, err = s.loadOld(st); err != nil {
		return nil, nil, err
	}
	if newRoot, err = s.loadNext(st); err != nil {
		return nil, nil, err
	}
	return oldRoot, newRoot, nil
}

// SwitchReplacement makes the new root the one that signs. From here on every certificate this controller signs, for an
// approved request or for a service, comes from the new root; certificates the old root already signed keep working for
// as long as devices trust the old root. The old root's key stays here until it is retired, so a planned replacement can
// still go back (SwitchBack); a stolen-key replacement never can.
func (s *CAService) SwitchReplacement(by string) (*ReplaceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.standalone() {
		return nil, ErrReplaceShared
	}
	st, err := s.replaceState()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNoReplacement
	}
	if st.Phase != ReplacePrepared {
		return nil, fmt.Errorf("%w: the new root already signs", ErrConflict)
	}
	next, err := s.loadNext(st)
	if err != nil {
		return nil, err
	}
	st.Phase, st.SwitchedAt, st.SwitchedBy = ReplaceSwitched, time.Now().UTC(), by
	if err := s.saveReplaceState(st); err != nil {
		return nil, err
	}
	s.ca = next
	return st, nil
}

// SwitchBack returns signing to the old root. It works only in a planned replacement and only before the old root is
// retired: after a theft the old key is not to be used again.
func (s *CAService) SwitchBack() (*ReplaceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.standalone() {
		return nil, ErrReplaceShared
	}
	st, err := s.replaceState()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNoReplacement
	}
	if st.Phase != ReplaceSwitched {
		return nil, fmt.Errorf("%w: the new root has not started signing", ErrConflict)
	}
	if st.Mode == ReplaceStolen {
		return nil, fmt.Errorf("%w: the old key was stolen, so it never signs again; go on with the new root", ErrConflict)
	}
	old, err := s.loadOld(st)
	if err != nil {
		return nil, err
	}
	st.Phase, st.SwitchedAt, st.SwitchedBy = ReplacePrepared, time.Time{}, ""
	if err := s.saveReplaceState(st); err != nil {
		return nil, err
	}
	s.ca = old
	return st, nil
}

// SetRetireCheck sets what is asked before the old root is retired: it lists what still depends on the old root, for
// example clusters that hold an intermediate signed by it. An error means the answer is unknown, and retiring is refused.
func (s *CAService) SetRetireCheck(f func() ([]string, error)) {
	s.mu.Lock()
	s.retireCheck = f
	s.mu.Unlock()
}

// RetireOldRoot ends a replacement: the old root's key is destroyed and the new root takes its place in the data
// directory. Devices and services that still trust only the old root stop being accepted for anything new from here on,
// and nothing can bring it back, so the caller must give the old root's fingerprint as proof it means this one.
// A planned replacement keeps no copy; after a theft the thief's copy is the only one left.
func (s *CAService) RetireOldRoot(by, oldFingerprint string) (*ReplaceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.standalone() {
		return nil, ErrReplaceShared
	}
	st, err := s.replaceState()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNoReplacement
	}
	if st.Phase != ReplaceSwitched {
		return nil, fmt.Errorf("%w: the new root must be signing before the old one can be retired", ErrConflict)
	}
	if sameFingerprintText(oldFingerprint) != sameFingerprintText(st.OldFingerprint) {
		return nil, fmt.Errorf("%w: give the fingerprint of the old root (%s) to confirm it is the one to retire", ErrInvalidInput, st.OldFingerprint)
	}
	// No check wired means nobody can say what depends on the old root, and this cannot be undone: refuse.
	if s.retireCheck == nil {
		return nil, fmt.Errorf("%w: nothing is set up to check whether clusters still depend on the old root, so it was not retired", ErrConflict)
	}
	using, err := s.retireCheck()
	if err != nil {
		return nil, fmt.Errorf("%w: it could not be checked whether anything still depends on the old root, so it was not retired: %v", ErrConflict, err)
	}
	if len(using) > 0 {
		return nil, fmt.Errorf("%w: still depends on the old root: %s", ErrConflict, strings.Join(using, ", "))
	}
	next, err := s.loadNext(st)
	if err != nil {
		return nil, err
	}
	st.Phase = ReplaceRetiring
	if err := s.saveReplaceState(st); err != nil {
		return nil, err
	}
	if err := s.finishRetire(st, next, by); err != nil {
		return nil, fmt.Errorf("the old root is being retired and will finish when the controller restarts: %w", err)
	}
	return st, nil
}

func sameFingerprintText(f string) string {
	return strings.ToUpper(strings.NewReplacer(":", "", " ", "").Replace(f))
}

// finishRetire puts the new root where the old one was and removes what is left of both. Every step can run again, so a
// crash at any point is finished by the next start. The record of what happened is written before the working record goes.
func (s *CAService) finishRetire(st *ReplaceState, next *ca.CA, by string) error {
	if err := next.Save(s.dir); err != nil { // certificate first, key last, each in one step
		return err
	}
	done := map[string]any{"mode": st.Mode, "started_at": st.StartedAt, "started_by": st.By, "retired_at": time.Now().UTC(), "retired_by": by,
		"old_fingerprint": st.OldFingerprint, "new_fingerprint": st.NewFingerprint}
	b, err := json.Marshal(done)
	if err != nil {
		return err
	}
	if err := putSetting(s.db.DB(), s.repl, caReplacedPrefix+strings.ToLower(sameFingerprintText(st.NewFingerprint))[:16], string(b)); err != nil {
		return err
	}
	if err := os.RemoveAll(s.nextDir()); err != nil {
		return err
	}
	if err := deleteSettings(s.db.DB(), s.repl, caReplaceSetting); err != nil {
		return err
	}
	s.ca = next
	return nil
}

// switchedRoot is the root that signs after a restart when a replacement has switched: the new one, whatever else is in
// the data directory. If the record cannot be read it fails instead of falling back to the old root, which may be the
// stolen one. It returns nil, nil when no replacement has switched.
func (s *CAService) switchedRoot() (*ca.CA, error) {
	st, err := s.replaceState()
	if err != nil {
		return nil, err
	}
	if st == nil || (st.Phase != ReplaceSwitched && st.Phase != ReplaceRetiring) {
		return nil, nil
	}
	if !s.standalone() {
		// The record says the new root signs, but this start has the fleet secret or holder keys on, whose paths load the
		// old root. Signing with it again, which after a theft is the stolen one, is worse than not signing.
		return nil, fmt.Errorf("%w: a replacement of the root has switched, and replacing a shared root is not built yet, so this controller will not sign until it runs standalone again", ErrReplaceShared)
	}
	next, err := s.loadNext(st)
	if err != nil {
		return nil, err
	}
	if st.Phase == ReplaceRetiring { // a retirement that a crash interrupted: finish it
		if err := s.finishRetire(st, next, st.By); err != nil && s.warn != nil {
			s.warn("The retirement of the old CA root could not be finished; it will be tried again at the next start", err)
		}
	}
	return next, nil
}
