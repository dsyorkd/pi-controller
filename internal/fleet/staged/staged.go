// Package staged holds the parts that every staged change of a fleet-wide key has in common: the record kept as a claim
// that only the leader writes (compare-and-set against the record the caller read), the acknowledgement each member
// leaves, and small helpers for lists of members. The change of the fleet secret (package rotation) and the changes of
// the signing key and the stored-secrets key are built on it. Nothing here knows what a phase is: each change defines
// its own phases and levels and only tells this package how far a member has got as a number.
package staged

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

// ErrStale says the stored record is not the one the caller read, so nothing was written.
var ErrStale = errors.New("the record changed while it was being written")

// OverdueAfter is how long a change may run before its status says so.
const OverdueAfter = 24 * time.Hour

// BarrierTimeout is how long the leader waits to have applied everything committed before it works on a record.
const BarrierTimeout = 10 * time.Second

// Ack is what a member tells the others: which attempt (the nonce of the record) and how far it has got.
type Ack struct {
	Nonce string
	Level int
}

// String is the stored form, "<nonce>:<level>".
func (a Ack) String() string { return a.Nonce + ":" + strconv.Itoa(a.Level) }

// ParseAck reads the stored form. An unreadable value is no acknowledgement.
func ParseAck(v string) (Ack, bool) {
	nonce, level, found := strings.Cut(v, ":")
	n, err := strconv.Atoi(level)
	if !found || err != nil {
		return Ack{}, false
	}
	return Ack{Nonce: nonce, Level: n}, true
}

// NewNonce is a fresh random attempt name.
func NewNonce() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// Has says whether id is in list.
func Has(list []string, id string) bool {
	for _, s := range list {
		if s == id {
			return true
		}
	}
	return false
}

// Without is list without the dropped ids.
func Without(list []string, drop ...string) []string {
	var out []string
	for _, s := range list {
		if !Has(drop, s) {
			out = append(out, s)
		}
	}
	return out
}

// Late lists the members that have not yet reached level for this attempt.
func Late(members []string, nonce string, level int, get func(id string) (Ack, bool, error)) ([]string, error) {
	var late []string
	for _, id := range members {
		a, ok, err := get(id)
		if err != nil {
			return nil, err
		}
		if !ok || a.Nonce != nonce || a.Level < level {
			late = append(late, id)
		}
	}
	return late, nil
}

// Node is what the store needs from the replicated group.
type Node interface {
	Barrier(timeout time.Duration) error
	ClaimExpecting(key, value string, expect *string, timeout time.Duration) error
}

// Replicator writes a command to the group.
type Replicator interface {
	Replicate(cmd replicated.Command) error
}

// Store keeps one record as a claim: the setting holds "<owner>|0|<base64 json of the record>".
type Store struct {
	Owner string
	Key   string
	Node  Node
	Repl  Replicator
	// Setting reads a setting on this member.
	Setting func(key string) (value string, ok bool, err error)
	// Timeout is how long a write waits to be applied.
	Timeout time.Duration
}

// Encode is the stored form of a record.
func (s Store) Encode(rec any) (string, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	return replicated.ClaimValue(s.Owner, 0, base64.RawURLEncoding.EncodeToString(raw)), nil
}

// Get reads the record into rec. found is false when there is none.
func (s Store) Get(rec any) (found bool, err error) {
	v, ok, err := s.Setting(s.Key)
	if err != nil || !ok {
		return false, err
	}
	i := strings.LastIndex(v, "|")
	if i < 0 {
		return false, errors.New("the record is not readable")
	}
	raw, err := base64.RawURLEncoding.DecodeString(v[i+1:])
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, rec)
}

// check refuses a write that is not about the record the caller read: it must be stored exactly as the caller would
// store it (old nil: no record at all).
func (s Store) check(old any) error {
	cur, exists, err := s.Setting(s.Key)
	if err != nil {
		return err
	}
	if old == nil {
		if exists {
			return ErrStale
		}
		return nil
	}
	want, err := s.Encode(old)
	if err != nil {
		return err
	}
	if !exists || cur != want {
		return ErrStale
	}
	return nil
}

// Claim writes next in place of old (nil: create). Before it looks at the stored record the leader waits until it has
// applied everything committed, and the claim itself carries old, so every member compares it with its own copy when it
// applies it: a leader that is behind, or a late writer, changes nothing and gets ErrStale.
func (s Store) Claim(old, next any) error {
	if err := s.Node.Barrier(s.barrier()); err != nil {
		return err
	}
	if err := s.check(old); err != nil {
		return err
	}
	v, err := s.Encode(next)
	if err != nil {
		return err
	}
	var expect *string
	if old != nil {
		x, err := s.Encode(old)
		if err != nil {
			return err
		}
		expect = &x
	}
	err = s.Node.ClaimExpecting(s.Key, v, expect, s.Timeout)
	if errors.Is(err, replicated.ErrClaimed) {
		return ErrStale
	}
	return err
}

// Delete removes old, with the same checks as Claim.
func (s Store) Delete(old any) error {
	if err := s.Node.Barrier(s.barrier()); err != nil {
		return err
	}
	if err := s.check(old); err != nil {
		return err
	}
	return s.Repl.Replicate(replicated.Command{Type: replicated.CmdDeleteSetting, Key: s.Key})
}

func (s Store) barrier() time.Duration { return BarrierTimeout }
