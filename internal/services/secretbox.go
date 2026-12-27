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
}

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
			if err := os.WriteFile(keyPath, key, 0o600); err != nil {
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
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("make nonce: %w", err)
	}
	return boundPrefix + base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), []byte(aad))), nil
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
