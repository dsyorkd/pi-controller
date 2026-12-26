// Package rotation changes the fleet secret on a running fleet.
//
// A change is a short series of phases that every listed member walks through in order, driven by one record that only
// the leader writes (see Record) and one acknowledgement per member. Nothing here touches the network, the files or the
// keyrings itself: everything it needs from the outside is the Env interface, so every step can be tested, and every
// crash point can be injected, without a real fleet.
//
// The new secret is delivered to each remaining member sealed to that member's own key, never under the old secret, so
// a member that is left out cannot learn it. The old secret stays accepted until every listed member has finished.
package rotation

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

// Phase is how far a change has got. They run in this order.
type Phase string

const (
	// PhaseRevoke: certificates of members being locked out are revoked, and every listed member has to confirm the
	// revocation is in force on it. No secret exists yet.
	PhaseRevoke Phase = "revoke"
	// PhasePrepare: the new secret is in the record, sealed to each listed member. Members add it as a generation that
	// only opens data.
	PhasePrepare Phase = "prepare"
	// PhaseSwitch: members make the new generation the one that seals.
	PhaseSwitch Phase = "switch"
	// PhaseSnapshot: members take a snapshot so what they keep is sealed under the new generation.
	PhaseSnapshot Phase = "snapshot"
	// PhaseRetire: members drop the old generations.
	PhaseRetire Phase = "retire"
)

// Level is how far one member has got, as it tells the others. A higher level includes the lower ones.
type Level int

// The levels a member acknowledges, one for each phase's work.
const (
	LevelNone Level = iota
	LevelRevoked
	LevelPrepared
	LevelSwitched
	LevelSnapshotted
	LevelRetired
)

func (p Phase) level() Level {
	switch p {
	case PhaseRevoke:
		return LevelRevoked
	case PhasePrepare:
		return LevelPrepared
	case PhaseSwitch:
		return LevelSwitched
	case PhaseSnapshot:
		return LevelSnapshotted
	case PhaseRetire:
		return LevelRetired
	}
	return LevelNone
}

func (p Phase) next() Phase {
	switch p {
	case PhaseRevoke:
		return PhasePrepare
	case PhasePrepare:
		return PhaseSwitch
	case PhaseSwitch:
		return PhaseSnapshot
	case PhaseSnapshot:
		return PhaseRetire
	}
	return ""
}

// Record is the replicated record of a change under way. Only the leader writes it, and every write names the epoch
// and phase it replaces, so two changes cannot run at once and a new leader carries on from what it finds.
type Record struct {
	// Epoch is the number of the generation being made.
	Epoch int `json:"epoch"`
	// Nonce is unique to this attempt. Acknowledgements carry it, so one left over from an attempt that was aborted
	// never counts for the next one that gets the same epoch.
	Nonce string `json:"nonce"`
	Phase Phase  `json:"phase"`
	// KeyID names the new generation (never the secret).
	KeyID string `json:"key_id,omitempty"`
	// Members are the members that must finish, taken from the certificate list when the change started. A member is
	// dropped from it when its certificate is revoked or the operator drops it.
	Members []string `json:"members"`
	// Revoke lists members whose certificates are revoked in the first phase.
	Revoke []string `json:"revoke,omitempty"`
	// Wraps holds the new secret sealed to each listed member's key, from the prepare phase on.
	Wraps   map[string][]byte `json:"wraps,omitempty"`
	Started time.Time         `json:"started"`
}

// Errors a caller may want to tell apart.
var (
	ErrRunning    = errors.New("a change of the fleet secret is already running")
	ErrNoRotation = errors.New("no change of the fleet secret is running")
	ErrTooLate    = errors.New("the new secret is already in use on some members: it can only be finished, or members dropped")
	ErrStale      = errors.New("the record changed while it was being written")
	ErrNotLeader  = errors.New("only the leader runs a change of the fleet secret")
)

// Ack is what a member tells the others: which attempt, and how far it has got.
type Ack struct {
	Nonce string
	Level Level
}

// Env is everything a change needs from the outside.
type Env interface {
	Self() string
	IsLeader() bool
	Now() time.Time

	// Record reads the record. ClaimRecord writes next in place of old (create when old is nil) and returns ErrStale if
	// the stored record is not old. DeleteRecord removes old, with the same check.
	Record() (Record, bool, error)
	ClaimRecord(old *Record, next Record) error
	DeleteRecord(old Record) error

	// Ack reads what a member has acknowledged, for one attempt (its nonce); PutAck writes this member's own.
	Ack(id string) (a Ack, ok bool, err error)
	PutAck(a Ack) error

	// Certificates lists the ids of members with a fleet certificate that is valid and not revoked. MemberKey is a
	// member's published public key. Revoke revokes the certificates of the ids (idempotent); RevocationInForce says
	// whether this member's own checks refuse all of them.
	Certificates() ([]string, error)
	MemberKey(id string) ([]byte, bool, error)
	Revoke(ids []string) error
	RevocationInForce(ids []string) (bool, error)

	// Keyset reads this member's generations and SaveKeyset replaces them in one step. Apply installs a keyset in every
	// keyring the process holds (gossip, records, shared secrets, certificate authority).
	Keyset() (*fleetsecret.Keyset, error)
	SaveKeyset(*fleetsecret.Keyset) error
	Apply(*fleetsecret.Keyset) error

	// Reseal writes the shared secrets and the CA root again under the current generation (leader only, idempotent).
	// Snapshot takes a snapshot and compacts the log on this member.
	Reseal() error
	Snapshot() error

	// Wrap seals a secret to a member's public key for one epoch and member; Unwrap opens this member's own.
	Wrap(pub []byte, epoch int, id string, secret []byte) ([]byte, error)
	Unwrap(epoch int, blob []byte) ([]byte, error)
}

// Engine runs a change from one member's point of view.
type Engine struct {
	env Env
	mu  sync.Mutex
}

// New returns the engine for a member.
func New(env Env) *Engine { return &Engine{env: env} }

// StartOptions say who is left out.
type StartOptions struct {
	// Revoke are members whose certificates are revoked first. They are not listed and never get the new secret.
	Revoke []string
	// Without are members left out without revoking their certificates: they miss the change and rejoin later.
	Without []string
}

func has(list []string, id string) bool {
	for _, s := range list {
		if s == id {
			return true
		}
	}
	return false
}

func remove(list []string, drop ...string) []string {
	var out []string
	for _, s := range list {
		if !has(drop, s) {
			out = append(out, s)
		}
	}
	return out
}

// Start begins a change. The leader only. It fails, naming the member, when a member that should get the secret has no
// key, and with ErrRunning when a change is under way.
func (e *Engine) Start(opts StartOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.env.IsLeader() {
		return ErrNotLeader
	}
	if _, ok, err := e.env.Record(); err != nil {
		return err
	} else if ok {
		return ErrRunning
	}
	ks, err := e.env.Keyset()
	if err != nil {
		return err
	}
	certs, err := e.env.Certificates()
	if err != nil {
		return err
	}
	members := remove(remove(certs, opts.Revoke...), opts.Without...)
	if !has(members, e.env.Self()) {
		return fmt.Errorf("this member (%s) must be one of those that get the new secret", e.env.Self())
	}
	sort.Strings(members)
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	rec := Record{Epoch: ks.Current().N + 1, Nonce: hex.EncodeToString(nonce), Members: members, Revoke: opts.Revoke, Started: e.env.Now()}
	if len(opts.Revoke) > 0 {
		if err := e.env.Revoke(opts.Revoke); err != nil {
			return err
		}
		rec.Phase = PhaseRevoke
		return e.env.ClaimRecord(nil, rec)
	}
	next, err := e.prepare(rec)
	if err != nil {
		return err
	}
	return e.env.ClaimRecord(nil, next)
}

// prepare makes the new secret and seals it to each listed member's key.
func (e *Engine) prepare(rec Record) (Record, error) {
	certs, err := e.env.Certificates()
	if err != nil {
		return rec, err
	}
	rec.Members = remove(rec.Members, remove(rec.Members, certs...)...) // only members that still have a valid certificate
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return rec, err
	}
	secret := []byte(hex.EncodeToString(raw))
	rec.Wraps = map[string][]byte{}
	for _, id := range rec.Members {
		pub, ok, err := e.env.MemberKey(id)
		if err != nil {
			return rec, err
		}
		if !ok {
			return rec, fmt.Errorf("member %s has not published a key yet, so it cannot be given the new secret (give it a moment, or leave it out with --without)", id)
		}
		blob, err := e.env.Wrap(pub, rec.Epoch, id, secret)
		if err != nil {
			return rec, err
		}
		rec.Wraps[id] = blob
	}
	rec.KeyID = fleetsecret.Generation{N: rec.Epoch, Secret: secret}.ID()
	rec.Phase = PhasePrepare
	return rec, nil
}

// Abort stops a change that has not reached the switch. Members drop the unused generation on their next step.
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
		return ErrNoRotation
	}
	if rec.Phase.level() >= LevelSwitched {
		return ErrTooLate
	}
	return e.env.DeleteRecord(rec)
}

// Without drops members from a change that is running. In the revoke phase and after the switch it cuts each one's
// certificate first, in the same step: in the revoke phase because the change is about locking members out and a
// member that cannot confirm the revocation must not hold it back, after the switch because the member will not get the
// new secret and must not keep a valid certificate.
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
		return ErrNoRotation
	}
	if has(ids, e.env.Self()) {
		return errors.New("the leader cannot drop itself from a change it is running")
	}
	if rec.Phase == PhaseRevoke || rec.Phase.level() >= LevelSwitched {
		if err := e.env.Revoke(ids); err != nil {
			return err
		}
	}
	next := rec
	next.Members = remove(rec.Members, ids...)
	next.Revoke = rec.Revoke
	next.Wraps = map[string][]byte{}
	for id, w := range rec.Wraps {
		if has(next.Members, id) {
			next.Wraps[id] = w
		}
	}
	return e.env.ClaimRecord(&rec, next)
}

// Status says where a change is.
type Status struct {
	Running bool
	Epoch   int
	Phase   Phase
	Members []string
	// Late are listed members that have not yet done what the current phase needs.
	Late []string
	Age  time.Duration
	// Overdue is true after 24 hours: the operator decides whether to wait or drop the late members.
	Overdue bool
}

// OverdueAfter is how long a change may run before status says so.
const OverdueAfter = 24 * time.Hour

// Status reads where a change is. It never includes a secret.
func (e *Engine) Status() (Status, error) {
	rec, ok, err := e.env.Record()
	if err != nil || !ok {
		return Status{}, err
	}
	st := Status{Running: true, Epoch: rec.Epoch, Phase: rec.Phase, Members: rec.Members, Age: e.env.Now().Sub(rec.Started)}
	st.Overdue = st.Age > OverdueAfter
	late, err := e.late(rec)
	st.Late = late
	return st, err
}

func (e *Engine) late(rec Record) ([]string, error) {
	var late []string
	for _, id := range rec.Members {
		a, ok, err := e.env.Ack(id)
		if err != nil {
			return nil, err
		}
		if !ok || a.Nonce != rec.Nonce || a.Level < rec.Phase.level() {
			late = append(late, id)
		}
	}
	return late, nil
}

// Step does what this member has to do now, then, on the leader, moves the change on if every listed member has
// finished the current phase. Call it on every member at a steady pace. Every step is safe to repeat and safe to be
// interrupted: what it does is decided from the record, the acknowledgements and this member's own keyset.
func (e *Engine) Step() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec, ok, err := e.env.Record()
	if err != nil {
		return err
	}
	if !ok {
		return e.cleanUp()
	}
	if has(rec.Members, e.env.Self()) {
		if err := e.memberStep(rec); err != nil {
			return err
		}
	}
	if e.env.IsLeader() {
		return e.advance(rec)
	}
	return nil
}

// cleanUp runs when no change is running: a generation newer than the current one is an abandoned preparation. Older
// ones are never dropped here: only the retire phase drops them, because a member that has not yet caught up with the
// log would otherwise see "no change" while one is running.
func (e *Engine) cleanUp() error {
	ks, err := e.env.Keyset()
	if err != nil {
		return err
	}
	cur := ks.Current().N
	next := ks.Drop(func(n int) bool { return n > cur })
	if len(next.Gens) == len(ks.Gens) {
		return nil
	}
	if err := e.env.SaveKeyset(next); err != nil {
		return err
	}
	return e.env.Apply(next)
}

func (e *Engine) ack(rec Record, lvl Level) error {
	have, ok, err := e.env.Ack(e.env.Self())
	if err != nil {
		return err
	}
	if ok && have.Nonce == rec.Nonce && have.Level >= lvl {
		return nil
	}
	return e.env.PutAck(Ack{Nonce: rec.Nonce, Level: lvl})
}

// memberStep walks this member through every phase up to the record's, in order, so a member that was away catches up
// in one go.
func (e *Engine) memberStep(rec Record) error {
	level := rec.Phase.level()
	if rec.Phase == PhaseRevoke {
		done, err := e.env.RevocationInForce(rec.Revoke)
		if err != nil || !done {
			return err
		}
		return e.ack(rec, LevelRevoked)
	}
	ks, err := e.env.Keyset()
	if err != nil {
		return err
	}
	ks, err = e.dropStale(rec, ks)
	if err != nil {
		return err
	}
	if !ks.Has(rec.Epoch) {
		blob, ok := rec.Wraps[e.env.Self()]
		if !ok {
			return nil // not given the secret: it takes no part
		}
		secret, err := e.env.Unwrap(rec.Epoch, blob)
		if err != nil {
			return err
		}
		if g := (fleetsecret.Generation{N: rec.Epoch, Secret: secret}); rec.KeyID != "" && g.ID() != rec.KeyID {
			return errors.New("the secret in the wrap does not match the record: refusing it")
		}
		ks = ks.WithGeneration(rec.Epoch, secret)
		if err := e.env.SaveKeyset(ks); err != nil {
			return err
		}
		if err := e.env.Apply(ks); err != nil {
			return err
		}
	}
	if err := e.ack(rec, LevelPrepared); err != nil {
		return err
	}
	if level >= LevelSwitched && ks.Current().N != rec.Epoch {
		cur, err := ks.MakeCurrent(rec.Epoch)
		if err != nil {
			return err
		}
		if err := e.env.SaveKeyset(cur); err != nil {
			return err
		}
		if err := e.env.Apply(cur); err != nil {
			return err
		}
		ks = cur
	}
	if level >= LevelSwitched {
		if err := e.ack(rec, LevelSwitched); err != nil {
			return err
		}
	}
	if level >= LevelSnapshotted {
		if err := e.snapshotOnce(rec); err != nil {
			return err
		}
	}
	if level >= LevelRetired {
		return e.retire(rec, ks)
	}
	return nil
}

// dropStale removes a generation with this epoch's number that is not this attempt's: left from an attempt that was
// aborted. If it is already the current one the member and the record disagree, and nothing is done.
func (e *Engine) dropStale(rec Record, ks *fleetsecret.Keyset) (*fleetsecret.Keyset, error) {
	if rec.KeyID == "" {
		return ks, nil
	}
	for _, g := range ks.Gens {
		if g.N != rec.Epoch || g.ID() == rec.KeyID {
			continue
		}
		if ks.Current().N == rec.Epoch {
			return ks, errors.New("this member seals with a generation that is not the one in the record: refusing to go on")
		}
		next := ks.Drop(func(n int) bool { return n == rec.Epoch })
		if err := e.env.SaveKeyset(next); err != nil {
			return ks, err
		}
		return next, e.env.Apply(next)
	}
	return ks, nil
}

// snapshotOnce takes the snapshot unless this member has already said it did.
func (e *Engine) snapshotOnce(rec Record) error {
	have, ok, err := e.env.Ack(e.env.Self())
	if err != nil {
		return err
	}
	if ok && have.Nonce == rec.Nonce && have.Level >= LevelSnapshotted {
		return nil
	}
	if err := e.env.Snapshot(); err != nil {
		return err
	}
	return e.ack(rec, LevelSnapshotted)
}

func (e *Engine) retire(rec Record, ks *fleetsecret.Keyset) error {
	next := ks.Drop(func(n int) bool { return n < rec.Epoch })
	if len(next.Gens) != len(ks.Gens) {
		if err := e.env.SaveKeyset(next); err != nil {
			return err
		}
		if err := e.env.Apply(next); err != nil {
			return err
		}
	}
	return e.ack(rec, LevelRetired)
}

// advance is the leader's part: drop members that no longer have a valid certificate, then move to the next phase when
// every listed member has done the current one.
func (e *Engine) advance(rec Record) error {
	certs, err := e.env.Certificates()
	if err != nil {
		return err
	}
	if gone := remove(rec.Members, certs...); len(gone) > 0 {
		next := rec
		next.Members = remove(rec.Members, gone...)
		next.Wraps = map[string][]byte{}
		for id, w := range rec.Wraps {
			if has(next.Members, id) {
				next.Wraps[id] = w
			}
		}
		if err := e.env.ClaimRecord(&rec, next); err != nil {
			return err
		}
		rec = next
	}
	late, err := e.late(rec)
	if err != nil || len(late) > 0 {
		return err
	}
	switch rec.Phase {
	case PhaseRevoke:
		next, err := e.prepare(rec)
		if err != nil {
			return err
		}
		return e.env.ClaimRecord(&rec, next)
	case PhaseSwitch:
		if err := e.env.Reseal(); err != nil {
			return err
		}
	case PhaseRetire:
		return e.env.DeleteRecord(rec)
	}
	next := rec
	next.Phase = rec.Phase.next()
	return e.env.ClaimRecord(&rec, next)
}
