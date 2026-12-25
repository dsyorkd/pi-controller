package ca

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/hkdf"
)

// A node that may hold the fleet's root key has a key pair of its own. The root
// is sealed to its public key, so no shared secret opens it: only that node can,
// and a node that was never given a copy cannot.

const (
	holderKeyFile = "holder.key"
	holderAD      = "pi-controller-ca-holder-v1"
	holderKeyPEM  = "PI CONTROLLER HOLDER KEY"
)

// HolderKey is a node's key for receiving the root.
type HolderKey struct{ priv *ecdh.PrivateKey }

// LoadOrCreateHolderKey reads the node's holder key from dir, making and saving
// it (mode 0600) the first time.
func LoadOrCreateHolderKey(dir string) (*HolderKey, error) {
	path := filepath.Join(dir, holderKeyFile)
	raw, err := os.ReadFile(path) //nolint:gosec // fixed name under the configured dir
	if err == nil {
		blk, _ := pem.Decode(raw)
		if blk == nil || blk.Type != holderKeyPEM {
			return nil, fmt.Errorf("ca: %s is not a holder key (damaged or the wrong kind of file); move it aside only if this node never held the root", path)
		}
		priv, perr := ecdh.X25519().NewPrivateKey(blk.Bytes)
		if perr != nil {
			return nil, fmt.Errorf("ca: %s: %w", path, perr)
		}
		return &HolderKey{priv: priv}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	enc := pem.EncodeToMemory(&pem.Block{Type: holderKeyPEM, Bytes: priv.Bytes()})
	if err := WriteFileAtomic(path, enc, 0o600); err != nil {
		return nil, err
	}
	return &HolderKey{priv: priv}, nil
}

// Public is the key others seal the root to.
func (k *HolderKey) Public() []byte { return k.priv.PublicKey().Bytes() }

// sealContext ties a sealed copy to the root certificate and to the node it is
// for, so a copy made for another root, or for another node, does not open.
func sealContext(rootDER []byte, nodeID string) []byte {
	sum := sha256.Sum256(rootDER)
	out := append([]byte(holderAD), 0)
	out = append(out, sum[:]...)
	out = append(out, 0)
	return append(out, nodeID...)
}

// HolderFingerprint is the hex SHA-256 of a holder's public key in pairs, for an
// admin to compare against what that node shows before the root is sealed to it.
func HolderFingerprint(pub []byte) string {
	return hexPairs(sha256.Sum256(pub))
}

// hexPairs writes a SHA-256 sum as upper-case hex pairs separated by colons, the form every fingerprint is shown in.
func hexPairs(sum [sha256.Size]byte) string {
	out := make([]byte, 0, len(sum)*3)
	for i, b := range sum {
		if i > 0 {
			out = append(out, ':')
		}
		out = append(out, fmt.Sprintf("%02X", b)...)
	}
	return string(out)
}

// Fingerprint is this holder key's public-key fingerprint.
func (k *HolderKey) Fingerprint() string { return HolderFingerprint(k.Public()) }

// ExportTo seals the CA (certificate and key) to the public key of the node
// called nodeID. The copy opens only for that node and only as this root.
func (c *CA) ExportTo(pub []byte, nodeID string) ([]byte, error) {
	peer, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("ca: holder public key: %w", err)
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	aead, err := holderAEAD(eph, peer, eph.PublicKey().Bytes(), peer.Bytes())
	if err != nil {
		return nil, err
	}
	plain, err := c.marshalPlain()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{}, eph.PublicKey().Bytes()...)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plain, sealContext(c.cert.Raw, nodeID)), nil
}

// ImportFrom opens a CA sealed to this holder's key for the node nodeID. rootDER
// is the root certificate the fleet says is current: a copy sealed for another
// root does not open, however it was made.
func (k *HolderKey) ImportFrom(blob []byte, nodeID string, rootDER []byte) (*CA, error) {
	const pubLen = 32
	if len(blob) < pubLen+12 {
		return nil, errors.New("ca: blob too short")
	}
	ephPub, err := ecdh.X25519().NewPublicKey(blob[:pubLen])
	if err != nil {
		return nil, fmt.Errorf("ca: malformed blob: %w", err)
	}
	aead, err := holderAEAD(k.priv, ephPub, ephPub.Bytes(), k.priv.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(blob) < pubLen+ns {
		return nil, errors.New("ca: blob too short")
	}
	plain, err := aead.Open(nil, blob[pubLen:pubLen+ns], blob[pubLen+ns:], sealContext(rootDER, nodeID))
	if err != nil {
		return nil, errors.New("ca: this key cannot open the CA (it was sealed to another node, or for another root)")
	}
	c, err := fromPlain(plain)
	if err != nil {
		return nil, err
	}
	if !c.SameCertificate(rootDER) {
		return nil, errors.New("ca: the sealed root is not the fleet's root")
	}
	return c, nil
}

// holderAEAD derives the key from the Diffie-Hellman result and both public keys.
func holderAEAD(priv *ecdh.PrivateKey, peer *ecdh.PublicKey, ephPub, holderPub []byte) (cipher.AEAD, error) {
	shared, err := priv.ECDH(peer)
	if err != nil {
		return nil, err
	}
	info := append(append([]byte("pi-controller ca holder seal"), ephPub...), holderPub...)
	k := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, shared, nil, info), k); err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// HolderKeyFingerprintAt reads the holder key in dir and returns its fingerprint.
// Unlike LoadOrCreateHolderKey it never makes a key: it is for commands that only
// look.
func HolderKeyFingerprintAt(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, holderKeyFile)); err != nil {
		return "", err
	}
	k, err := LoadOrCreateHolderKey(dir)
	if err != nil {
		return "", err
	}
	return k.Fingerprint(), nil
}
