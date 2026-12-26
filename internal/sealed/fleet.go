package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

// EnvelopePrefix starts a value sealed for the replicated log and its snapshots: sealed:fleet:v1:<kid>:<data>.
// <kid> names the key it was sealed with, so keys can be rotated without a new format.
const EnvelopePrefix = "sealed:fleet:v1:"

// Kinds and fields of the secrets that travel in replicated records. The envelope is bound to the record's
// replication key (a node's MAC address, a join request's poll hash, a cluster's name), never to a row id: row ids
// differ on every member.
const (
	KindNode    = "node"
	KindJoin    = "join"
	KindCluster = "cluster"
)

// ErrNoFleetKey is returned for an envelope when no fleet key is installed.
var ErrNoFleetKey = errors.New("sealed: this value is sealed for the fleet but no fleet key is available to open it")

// Keyring holds the keys that seal and open replicated records: the first is used to seal, all are tried by id to
// open, so an old key can be kept until every record sealed with it has been sealed again.
type Keyring struct {
	current string
	aeads   map[string]cipher.AEAD
}

// KeyID names a key: the first four bytes of its SHA-256, in hex.
func KeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:4])
}

// NewKeyring makes a keyring from 32-byte keys; the first one seals.
func NewKeyring(keys ...[]byte) (*Keyring, error) {
	if len(keys) == 0 {
		return nil, errors.New("sealed: a keyring needs at least one key")
	}
	k := &Keyring{aeads: map[string]cipher.AEAD{}}
	for i, key := range keys {
		blk, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("sealed: fleet key %d: %w", i, err)
		}
		g, err := cipher.NewGCM(blk)
		if err != nil {
			return nil, err
		}
		id := KeyID(key)
		k.aeads[id] = g
		if i == 0 {
			k.current = id
		}
	}
	return k, nil
}

var fleet atomic.Pointer[Keyring]

// UseFleet installs the keyring for replicated records. Nil turns it off.
func UseFleet(k *Keyring) { fleet.Store(k) }

// SwapFleet installs k and returns the previous keyring, so a test can put it back.
func SwapFleet(k *Keyring) *Keyring { return fleet.Swap(k) }

// FleetActive reports whether replicated records are sealed.
func FleetActive() bool { return fleet.Load() != nil }

// IsEnvelope reports whether v is sealed for the replicated log.
func IsEnvelope(v string) bool { return strings.HasPrefix(v, EnvelopePrefix) }

func recordAAD(kind, field, key string) string {
	return "pi-controller/fleet/" + kind + "/" + field + "/" + key
}

// SealRecord seals a secret for the replicated log or a snapshot. Empty values, values already sealed (either way)
// and every value while no fleet key is installed come back unchanged.
func SealRecord(kind, field, key, plain string) (string, error) {
	k := fleet.Load()
	if k == nil || plain == "" || IsSealed(plain) {
		return plain, nil
	}
	if key == "" {
		return "", fmt.Errorf("sealed: %s.%s has no record key to bind to", kind, field)
	}
	nonce := make([]byte, k.aeads[k.current].NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := k.aeads[k.current].Seal(nonce, nonce, []byte(plain), []byte(recordAAD(kind, field, key)))
	return EnvelopePrefix + k.current + ":" + base64.StdEncoding.EncodeToString(ct), nil
}

// OpenRecord opens an envelope. A value that is not an envelope is returned as it is (plain text from before, or a
// value sealed locally). An envelope that cannot be opened is an error, never an empty string.
func OpenRecord(kind, field, key, v string) (string, error) {
	if !IsEnvelope(v) {
		return v, nil
	}
	k := fleet.Load()
	if k == nil {
		return "", ErrNoFleetKey
	}
	rest := strings.TrimPrefix(v, EnvelopePrefix)
	kid, data, ok := strings.Cut(rest, ":")
	if !ok {
		return "", errors.New("sealed: malformed fleet envelope")
	}
	aead, ok := k.aeads[kid]
	if !ok {
		return "", fmt.Errorf("sealed: the fleet envelope was sealed with key %s, which this node does not have", kid)
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("sealed: malformed fleet envelope")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(recordAAD(kind, field, key)))
	if err != nil {
		return "", fmt.Errorf("sealed: %s.%s of %q cannot be opened: %w", kind, field, key, err)
	}
	return string(plain), nil
}

// ForStore decides what a member writes into its own database for a value that arrived in a replicated record. A
// plain value, or an envelope it can open while it has a local key, is returned as plain text for the models to seal
// with the local key. Whenever it cannot (no fleet key, an unknown key id, no local key yet, damage) the envelope text
// is returned unchanged and stored as it is: applying a record never fails or blanks on one member alone, or members
// would disagree about the fleet's state.
func ForStore(kind, field, key, v string) string {
	if !IsEnvelope(v) || !Active() {
		return v
	}
	if plain, err := OpenRecord(kind, field, key, v); err == nil {
		return plain
	}
	return v
}

// ForRecord is what a member puts into a replicated record or snapshot for a value read from its own database: the
// envelope text as it is when the value could not be opened (the row holds it unchanged), otherwise the plain value
// sealed for the fleet.
func ForRecord(kind, field, key, v string) (string, error) {
	if IsEnvelope(v) {
		return v, nil
	}
	return SealRecord(kind, field, key, v)
}
