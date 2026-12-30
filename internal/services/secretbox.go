package services

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fsutil"
)

const (
	sealedPrefix = "enc:v1:"
	boundPrefix  = "sealed:v1:"
	// boundPrefixV2 starts a value that names its key: sealed:v2:<key id>:<data>. This build opens them; none is written.
	boundPrefixV2 = "sealed:v2:"
)

// KeyID is the short name a v2 value gives for the key it was sealed with: derived from the key, so it needs no file
// and cannot name a different key than the one that opens the value.
func KeyID(key []byte) string {
	sum := sha256.Sum256(append([]byte("pi-controller/sealed-key-id\x00"), key...))
	return hex.EncodeToString(sum[:8])
}

// SecretBox encrypts small secrets, such as a router API key, before they are
// stored in the database. The key lives in a separate 0600 file next to the
// database, so a copied database file alone does not reveal the secrets.
type SecretBox struct {
	mu   sync.RWMutex
	aead cipher.AEAD
	// path and loaded let a box that shares its key with the fleet pick up a
	// key file that another part of the process replaced.
	path   string
	loaded time.Time
	// kid names the current key; others holds the keys that only open (by name).
	kid    string
	others map[string]cipher.AEAD
	// writeV2 makes SealBound name the key it uses (sealed:v2:). It is on while a change of the stored-secrets key has
	// switched this box to the new key and off again when the old key is dropped.
	writeV2 bool
}

// Files next to the key that hold the other key of a change under way: the new key before the switch, the old key after.
const (
	nextKeySuffix = ".next"
	oldKeySuffix  = ".old"
	// OldKeySuffix is the file next to secrets.key that holds a key kept only for opening what was sealed under it.
	OldKeySuffix = oldKeySuffix
)

// NewSecretBox loads the key from keyPath, creating it when missing. An empty
// path gives a key that lasts only as long as the process (used in tests and
// for in-memory databases).
func NewSecretBox(keyPath string) (*SecretBox, error) {
	key := make([]byte, 32)
	switch {
	case keyPath == "":
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate secret key: %w", err)
		}
	default:
		fsutil.RemoveStaleTemps(keyPath) // a crashed first start may have left a copy of the key
		b, err := os.ReadFile(keyPath)
		switch {
		case err == nil && len(b) == 32:
			key = b
		case err == nil:
			return nil, fmt.Errorf("secret key file %s has the wrong size", keyPath)
		case errors.Is(err, os.ErrNotExist):
			if _, err := rand.Read(key); err != nil {
				return nil, fmt.Errorf("generate secret key: %w", err)
			}
			if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
				return nil, fmt.Errorf("create key directory: %w", err)
			}
			if err := fsutil.WriteFileAtomic(keyPath, key, 0o600); err != nil {
				return nil, fmt.Errorf("write secret key: %w", err)
			}
		default:
			return nil, fmt.Errorf("read secret key: %w", err)
		}
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	box := &SecretBox{aead: aead, path: keyPath, kid: KeyID(key)}
	if keyPath != "" {
		if err := box.loadExtraKeys(); err != nil {
			return nil, err
		}
		if info, serr := os.Stat(keyPath); serr == nil {
			box.loaded = info.ModTime()
		}
	}
	return box, nil
}

// NewSecretBoxFromKey builds a box around a 32-byte key held in memory.
func NewSecretBoxFromKey(key []byte) (*SecretBox, error) {
	if len(key) != 32 {
		return nil, errors.New("secret key must be 32 bytes")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead, kid: KeyID(key)}, nil
}

// loadExtraKeys picks up the keys of a change that was under way when the process stopped: the new key (before the
// switch) and the old one (after it). Without them a restart in the middle would lose the ability to open values.
func (s *SecretBox) loadExtraKeys() error {
	for _, suffix := range []string{nextKeySuffix, oldKeySuffix} {
		b, err := os.ReadFile(s.path + suffix)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return fmt.Errorf("read secret key: %w", err)
		case len(b) != 32:
			return fmt.Errorf("secret key file %s has the wrong size", s.path+suffix)
		}
		if err := s.AddOpenKey(b); err != nil {
			return err
		}
		if suffix == oldKeySuffix {
			s.writeV2 = true // the switch happened: what is sealed from now on names its key
		}
	}
	return nil
}

// UseKey makes key the one that seals from now on. The key it replaces stays as a key that only opens, and from now on
// SealBound names its key (sealed:v2:), until DropOpenKeys.
func (s *SecretBox) UseKey(key []byte) error {
	if len(key) != 32 {
		return errors.New("secret key must be 32 bytes")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kid == KeyID(key) { // the key file was replaced first and the box has already picked it up
		s.writeV2 = len(s.others) > 0
		return nil
	}
	if s.others == nil {
		s.others = map[string]cipher.AEAD{}
	}
	s.others[s.kid] = s.aead
	s.aead, s.kid, s.writeV2 = aead, KeyID(key), true
	delete(s.others, s.kid)
	if s.path != "" {
		if info, serr := os.Stat(s.path); serr == nil {
			s.loaded = info.ModTime()
		}
	}
	return nil
}

// DropOpenKeys forgets every key that only opens and goes back to the old value format.
func (s *SecretBox) DropOpenKeys() {
	s.mu.Lock()
	s.others, s.writeV2 = nil, false
	s.mu.Unlock()
}

// Holds says whether the box can open values sealed with a key of this id (current or open-only).
func (s *SecretBox) Holds(kid string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.others[kid]
	return ok || kid == s.kid
}

// CurrentKeyID is the id of the key that seals.
func (s *SecretBox) CurrentKeyID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.kid
}

// AddOpenKey lets the box open v2 values sealed with another key. It is never used to seal.
func (s *SecretBox) AddOpenKey(key []byte) error {
	if len(key) != 32 {
		return errors.New("secret key must be 32 bytes")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.others == nil {
		s.others = map[string]cipher.AEAD{}
	}
	s.others[KeyID(key)] = aead
	return nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// current returns the cipher, first reloading the key file when it changed.
func (s *SecretBox) current() cipher.AEAD {
	if s.path != "" {
		if info, err := os.Stat(s.path); err == nil {
			s.mu.RLock()
			stale := !info.ModTime().Equal(s.loaded)
			s.mu.RUnlock()
			if stale {
				s.reload(info.ModTime())
			}
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.aead
}

func (s *SecretBox) reload(mod time.Time) {
	key, err := os.ReadFile(s.path)
	if err != nil || len(key) != 32 {
		return
	}
	aead, err := newAEAD(key)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.aead, s.loaded, s.kid = aead, mod, KeyID(key)
	s.mu.Unlock()
}

// Seal encrypts a secret into a printable string.
func (s *SecretBox) Seal(plain string) (string, error) {
	aead := s.current()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("make nonce: %w", err)
	}
	return sealedPrefix + base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// SealBound encrypts a secret so that it opens only with the same aad (its table, column and row). Values made this
// way start with sealed:v1: and are the ones the sealed package stores.
func (s *SecretBox) SealBound(plain, aad string) (string, error) {
	aead := s.current()
	s.mu.RLock()
	v2, kid := s.writeV2, s.kid
	s.mu.RUnlock()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("make nonce: %w", err)
	}
	data := base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), []byte(aad)))
	if v2 {
		return boundPrefixV2 + kid + ":" + data, nil
	}
	return boundPrefix + data, nil
}

// OpenBound reverses SealBound. It fails when the value, its key or its place is not the one it was sealed for.
func (s *SecretBox) OpenBound(sealed, aad string) (string, error) {
	if strings.HasPrefix(sealed, boundPrefixV2) {
		return s.openBoundV2(sealed, aad)
	}
	aead := s.current()
	if !strings.HasPrefix(sealed, boundPrefix) {
		return "", errors.New("value is not sealed")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, boundPrefix))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("sealed value is malformed")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(aad))
	if err != nil {
		// A v1 value does not name its key: while a change is under way it may be sealed with the other one.
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, other := range s.others {
			if p, oerr := other.Open(nil, raw[:other.NonceSize()], raw[other.NonceSize():], []byte(aad)); oerr == nil {
				return string(p), nil
			}
		}
		return "", errors.New("sealed value can't be opened with this key in this place")
	}
	return string(plain), nil
}

// openBoundV2 opens sealed:v2:<key id>:<data>: with the current key when the id is its, otherwise with the key of that id.
func (s *SecretBox) openBoundV2(sealed, aad string) (string, error) {
	kid, data, ok := strings.Cut(strings.TrimPrefix(sealed, boundPrefixV2), ":")
	if !ok {
		return "", errors.New("sealed value is malformed")
	}
	s.current() // picks up a key file that changed
	s.mu.RLock()
	aead := s.aead
	if kid != s.kid {
		aead = s.others[kid]
	}
	s.mu.RUnlock()
	if aead == nil {
		return "", errors.New("sealed value names a key this controller does not have")
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("sealed value is malformed")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(aad))
	if err != nil {
		return "", errors.New("sealed value can't be opened with this key in this place")
	}
	return string(plain), nil
}

// Open reverses Seal. It fails if the value was tampered with or sealed with another key.
func (s *SecretBox) Open(sealed string) (string, error) {
	aead := s.current()
	if !strings.HasPrefix(sealed, sealedPrefix) {
		return "", errors.New("value is not sealed")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("sealed value is malformed")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return "", errors.New("sealed value can't be opened with this key")
	}
	return string(plain), nil
}
