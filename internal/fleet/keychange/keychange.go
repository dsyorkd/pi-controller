// Package keychange replaces a key that every member of the fleet holds while the fleet keeps running: the key that
// signs sign-in tokens, and later the key that seals stored secrets.
//
// A change has two or three phases that every listed member walks through in order, driven by one record that only the leader
// writes and one acknowledgement per member (see package staged):
//
//	prepare: the new key is published to the members, sealed under the fleet secret. Each member accepts it but does not
//	         use it yet and says so.
//	switch:  once every member has accepted it, each member starts using the new key and, unless the change was started
//	         with Now, goes on accepting the old one until the change finishes, so that members that switch at different moments do not refuse each other
//	         (everyone has to sign in again once the change is over).
//	reseal:  only for a key that protects stored values (Options.Reseal): once every member has switched, each member
//	         seals again, under the new key, everything it holds that is sealed under the old one, and says so.
//
// When every member has finished the last phase the leader finishes: the new key becomes the fleet's key, the old one is dropped on
// every member and the record is removed. A change may be abandoned until the switch phase starts; after that it can
// only be finished. Nothing here touches settings, files or the network: everything it needs is the Env interface, so
// every step and every crash point can be tested without a real fleet.
package keychange

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/staged"
)

// Phase is how far a change has got.
type Phase string

// The phases, in order.
const (
	PhasePrepare Phase = "prepare"
	PhaseSwitch  Phase = "switch"
	PhaseReseal  Phase = "reseal"
)

// Levels a member acknowledges, one for each phase's work.
const (
	LevelPrepared = 1
	LevelSwitched = 2
	LevelResealed = 3
)

func (p Phase) level() int {
	switch p {
	case PhaseSwitch:
		return LevelSwitched
	case PhaseReseal:
		return LevelResealed
	default:
		return LevelPrepared
	}
}

// Record is the replicated record of a change under way. Only the leader writes it, and every write names the record it
// replaces, so two changes cannot run at once and a new leader carries on from what it finds.
type Record struct {
	Nonce   string    `json:"nonce"`
	Phase   Phase     `json:"phase"`
	Members []string  `json:"members"`
	Now     bool      `json:"now,omitempty"`
	Started time.Time `json:"started"`
}

// Errors a caller may want to tell apart.
var (
	ErrRunning   = errors.New("a change of this key is already running")
	ErrNoChange  = errors.New("no change of this key is running")
	ErrTooLate   = errors.New("the switch has begun; it can only be finished")
	ErrNotLeader = errors.New("only the leader can do this")
	ErrStale     = staged.ErrStale
)

// Env is everything a change needs from the outside.
type Env interface {
	Self() string
	IsLeader() bool
	Now() time.Time
	// Members lists the members now in the group.
	Members() ([]string, error)
	// Barrier waits until this member has applied everything the group committed so far. Leader only.
	Barrier() error
	// Blocked says why a change may not start now, or "" when it may.
	Blocked() (string, error)

	Record() (Record, bool, error)
	// ClaimRecord writes next in place of old (nil: no record yet); ErrStale when the stored record is not old.
	ClaimRecord(old *Record, next Record) error
	DeleteRecord(old Record) error
	Ack(id string) (staged.Ack, bool, error)
	PutAck(staged.Ack) error

	// Make creates the new key and shares it with the members. Leader only.
	Make() error
	// Accept makes this member accept the new key besides the current one. Safe to repeat.
	Accept() error
	// Use makes this member sign with the new key; it keeps accepting the old one unless dropOld. Safe to repeat.
	Use(dropOld bool) error
	// Reseal seals again, under the new key, what this member holds under the old one. Only called when the engine was
	// made with Options.Reseal. Safe to repeat.
	Reseal() error
	// Finish makes the new key the fleet's key and removes the shared copy of it. Leader only; safe to repeat.
	Finish() error
	// Settle drops what this member holds for a change that is not running (or was abandoned). On the leader it also
	// removes the shared copy of an abandoned key. Safe to repeat.
	Settle() error
}

// Options say what kind of key a change is for.
type Options struct {
	// Reseal adds the reseal phase after the switch, for a key that protects stored values.
	Reseal bool
}

// Engine runs a change from one member's point of view.
type Engine struct {
	env  Env
	opts Options
	mu   sync.Mutex
}

// New returns the engine for a member, for a key that protects nothing stored (the signing key).
func New(env Env) *Engine { return &Engine{env: env} }

// NewWith returns the engine for a member with options.
func NewWith(env Env, opts Options) *Engine { return &Engine{env: env, opts: opts} }

// StartOptions say how a change begins.
type StartOptions struct {
	// Now drops the old key as soon as the switch happens, not when the change finishes. For after a compromise.
	Now bool
}

// Start begins a change. The leader only.
func (e *Engine) Start(opts StartOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.env.IsLeader() {
		return ErrNotLeader
	}
	// Wait until this leader has applied everything the group committed, so a fresh mark or record is not missed.
	if err := e.env.Barrier(); err != nil {
		return err
	}
	if _, ok, err := e.env.Record(); err != nil {
		return err
	} else if ok {
		return ErrRunning
	}
	reason, err := e.env.Blocked()
	if err != nil {
		return err
	}
	if reason != "" {
		return fmt.Errorf("not started: %s", reason)
	}
	members, err := e.env.Members()
	if err != nil {
		return err
	}
	if len(members) == 0 {
		return errors.New("no members in the group")
	}
	nonce, err := staged.NewNonce()
	if err != nil {
		return err
	}
	if err := e.env.Make(); err != nil {
		return err
	}
	return e.env.ClaimRecord(nil, Record{Nonce: nonce, Phase: PhasePrepare, Members: members, Now: opts.Now, Started: e.env.Now()})
}

// Abort stops a change that has not reached the switch.
func (e *Engine) Abort() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.env.IsLeader() {
		return ErrNotLeader
	}
	rec, ok, err := e.env.Record()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoChange
	}
	if rec.Phase != PhasePrepare {
		return ErrTooLate
	}
	if err := e.env.DeleteRecord(rec); err != nil {
		return err
	}
	return e.env.Settle()
}

// Without drops members from a change that is running, so that members that are gone do not hold it back.
func (e *Engine) Without(ids ...string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.env.IsLeader() {
		return ErrNotLeader
	}
	rec, ok, err := e.env.Record()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoChange
	}
	next := rec
	next.Members = staged.Without(rec.Members, ids...)
	if len(next.Members) == len(rec.Members) {
		return nil
	}
	if !staged.Has(next.Members, e.env.Self()) {
		return errors.New("the leader cannot be left out of a change")
	}
	return e.env.ClaimRecord(&rec, next)
}

// Status says where a change is.
type Status struct {
	Running bool
	Phase   Phase
	Members []string
	Late    []string
	Now     bool
	Age     time.Duration
	Overdue bool
}

// Status reads where a change is.
func (e *Engine) Status() (Status, error) {
	rec, ok, err := e.env.Record()
	if err != nil || !ok {
		return Status{}, err
	}
	st := Status{Running: true, Phase: rec.Phase, Members: rec.Members, Now: rec.Now, Age: e.env.Now().Sub(rec.Started)}
	st.Overdue = st.Age > staged.OverdueAfter
	st.Late, err = staged.Late(rec.Members, rec.Nonce, rec.Phase.level(), e.env.Ack)
	return st, err
}

// Step does what this member has to do now, then, on the leader, moves the change on if every listed member has
// finished the current phase. Call it on every member at a steady pace: every step is safe to repeat and to be
// interrupted, because it is decided from the record and the acknowledgements.
func (e *Engine) Step() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec, ok, err := e.env.Record()
	if err != nil {
		return err
	}
	if !ok {
		return e.env.Settle()
	}
	if staged.Has(rec.Members, e.env.Self()) {
		if err := e.memberStep(rec); err != nil {
			return err
		}
	}
	if e.env.IsLeader() {
		return e.advance(rec)
	}
	return nil
}

func (e *Engine) memberStep(rec Record) error {
	if err := e.env.Accept(); err != nil {
		return fmt.Errorf("accept the new key: %w", err)
	}
	lvl := LevelPrepared
	if rec.Phase == PhaseSwitch || rec.Phase == PhaseReseal {
		if err := e.env.Use(rec.Now); err != nil {
			return fmt.Errorf("start using the new key: %w", err)
		}
		lvl = LevelSwitched
	}
	if rec.Phase == PhaseReseal {
		if err := e.env.Reseal(); err != nil {
			return fmt.Errorf("seal again under the new key: %w", err)
		}
		lvl = LevelResealed
	}
	have, ok, err := e.env.Ack(e.env.Self())
	if err != nil {
		return err
	}
	if ok && have.Nonce == rec.Nonce && have.Level >= lvl {
		return nil
	}
	return e.env.PutAck(staged.Ack{Nonce: rec.Nonce, Level: lvl})
}

func (e *Engine) advance(rec Record) error {
	late, err := staged.Late(rec.Members, rec.Nonce, rec.Phase.level(), e.env.Ack)
	if err != nil || len(late) > 0 {
		return err
	}
	switch {
	case rec.Phase == PhasePrepare:
		next := rec
		next.Phase = PhaseSwitch
		return e.env.ClaimRecord(&rec, next)
	case rec.Phase == PhaseSwitch && e.opts.Reseal:
		next := rec
		next.Phase = PhaseReseal
		return e.env.ClaimRecord(&rec, next)
	}
	if err := e.env.Finish(); err != nil {
		return fmt.Errorf("finish the change: %w", err)
	}
	return e.env.DeleteRecord(rec)
}
