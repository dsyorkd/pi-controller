package ca

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"
)

// Export returns the CA (certificate and key) encrypted under secret, so it
// can be replicated to other serving nodes. The secret must be high entropy
// (the fleet secret), not a password.
func (c *CA) Export(secret []byte) ([]byte, error) {
	if len(secret) < 16 {
		return nil, errors.New("ca: secret too short")
	}
	plain, err := c.marshalPlain()
	if err != nil {
		return nil, err
	}
	aead, err := aeadFor(secret)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, []byte("pi-controller-ca-v1")), nil
}

// Import decrypts a blob made by Export.
func Import(blob, secret []byte) (*CA, error) {
	aead, err := aeadFor(secret)
	if err != nil {
		return nil, err
	}
	if len(blob) < aead.NonceSize() {
		return nil, errors.New("ca: blob too short")
	}
	plain, err := aead.Open(nil, blob[:aead.NonceSize()], blob[aead.NonceSize():], []byte("pi-controller-ca-v1"))
	if err != nil {
		return nil, errors.New("ca: cannot decrypt the CA (wrong secret?)")
	}
	return fromPlain(plain)
}

// marshalPlain is the certificate and key in the form every export seals.
func (c *CA) marshalPlain() ([]byte, error) {
	if c.key == nil {
		return nil, ErrPublicOnly
	}
	keyDER, err := x509.MarshalECPrivateKey(c.key)
	if err != nil {
		return nil, err
	}
	plain := append(append([]byte{}, byte(len(c.cert.Raw)>>8), byte(len(c.cert.Raw))), c.cert.Raw...)
	return append(plain, keyDER...), nil
}

func fromPlain(plain []byte) (*CA, error) {
	if len(plain) < 2 {
		return nil, errors.New("ca: malformed blob")
	}
	n := int(plain[0])<<8 | int(plain[1])
	if len(plain) < 2+n {
		return nil, errors.New("ca: malformed blob")
	}
	key, err := x509.ParseECPrivateKey(plain[2+n:])
	if err != nil {
		return nil, fmt.Errorf("ca: parse key: %w", err)
	}
	return fromDER(plain[2:2+n], key)
}

func aeadFor(secret []byte) (cipher.AEAD, error) {
	k := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, []byte("pi-controller ca export")), k); err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
