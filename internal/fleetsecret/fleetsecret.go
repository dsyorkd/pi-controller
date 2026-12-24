// Package fleetsecret reads the fleet's shared secret file in one way for every
// use, and derives separate keys from it for separate purposes.
//
// Before this, gossip trimmed the file's whitespace and the other users did not,
// so a trailing newline gave nodes that gossiped but could not open each other's
// shared secrets, and one derived key was used for everything.
package fleetsecret

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"golang.org/x/crypto/hkdf"
)

// MinLen is the shortest secret, in bytes after trimming, that is accepted.
const MinLen = 16

// Load reads the secret, trimming surrounding whitespace, and returns it with
// warnings about anything weak: too short, or readable by other users.
func Load(path string) (secret []byte, warnings []string, err error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the path is the operator's configured secret file
	if err != nil {
		return nil, nil, fmt.Errorf("fleet secret %q could not be read: %w", path, err)
	}
	secret = []byte(strings.TrimSpace(string(raw)))
	if len(secret) == 0 {
		return nil, nil, fmt.Errorf("fleet secret %q is empty", path)
	}
	if len(secret) < MinLen {
		warnings = append(warnings, fmt.Sprintf("fleet secret %q is only %d bytes; use at least %d (see `pi fleet secret`)", path, len(secret), MinLen))
	}
	if runtime.GOOS != "windows" {
		if st, serr := os.Stat(path); serr == nil && st.Mode().Perm()&0o077 != 0 {
			warnings = append(warnings, fmt.Sprintf("fleet secret %q can be read by other users (mode %#o); make it 0600", path, st.Mode().Perm()))
		}
	}
	return secret, warnings, nil
}

// Legacy returns what earlier versions used as the secret: the file's bytes
// exactly as they are, whitespace included. It exists only to open data that
// was sealed before keys were derived one way (see ca.Import fallbacks).
func Legacy(path string) ([]byte, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the operator's configured secret file
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// LegacySharedKey is the key shared secrets were sealed under before v2.
func LegacySharedKey(raw []byte) []byte {
	sum := sha256.Sum256(append([]byte("pi-fleet/shared-secrets/v1\n"), raw...))
	return sum[:]
}

// LoadStrict is Load, but a weak secret is an error. Replication uses it: its
// secret protects the keys and the certificate authority the fleet shares.
func LoadStrict(path string) ([]byte, error) {
	secret, warnings, err := Load(path)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		return nil, errors.New(warnings[0])
	}
	return secret, nil
}

// Derive makes a 32-byte key for one purpose from the secret, so a key used for
// one thing says nothing about another. Name the purpose and a version in label.
func Derive(secret []byte, label string) []byte {
	k := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, []byte(label)), k); err != nil {
		panic(err) // HKDF over SHA-256 cannot fail to produce 32 bytes
	}
	return k
}

// GossipKey is the key gossip uses. It keeps the derivation gossip always had
// (SHA-256 of the trimmed secret), so nodes already running keep talking; a
// labelled key for gossip needs every node to change at once.
func GossipKey(secret []byte) []byte {
	sum := sha256.Sum256(secret)
	return sum[:]
}

// Generate writes a new random secret (32 bytes, hex) to path, readable only by
// its owner. It refuses to overwrite an existing file.
func Generate(path string) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the operator's chosen path
	if err != nil {
		return fmt.Errorf("create %s (it must not exist yet): %w", path, err)
	}
	if _, err := f.WriteString(hex.EncodeToString(b) + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
