package services

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const sealedPrefix = "enc:v1:"

// SecretBox encrypts small secrets, such as a router API key, before they are
// stored in the database. The key lives in a separate 0600 file next to the
// database, so a copied database file alone does not reveal the secrets.
type SecretBox struct{ aead cipher.AEAD }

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
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

// Seal encrypts a secret into a printable string.
func (s *SecretBox) Seal(plain string) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("make nonce: %w", err)
	}
	return sealedPrefix + base64.StdEncoding.EncodeToString(s.aead.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Open reverses Seal. It fails if the value was tampered with or sealed with another key.
func (s *SecretBox) Open(sealed string) (string, error) {
	if !strings.HasPrefix(sealed, sealedPrefix) {
		return "", errors.New("value is not sealed")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	if err != nil || len(raw) < s.aead.NonceSize() {
		return "", errors.New("sealed value is malformed")
	}
	plain, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], nil)
	if err != nil {
		return "", errors.New("sealed value can't be opened with this key")
	}
	return string(plain), nil
}
