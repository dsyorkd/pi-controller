package ca

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"
)

// SealToPublic seals plain to the X25519 public key pub, so that only the holder of the matching private key can open
// it. context is bound into the seal (for example the purpose and the member's id), so a value sealed for one use does
// not open for another. It is how a member's data key is delivered without a secret everyone already shares.
func SealToPublic(pub, context, plain []byte) ([]byte, error) {
	peer, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("ca: public key: %w", err)
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	aead, err := wrapAEAD(eph, peer, eph.PublicKey().Bytes(), peer.Bytes())
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append(append([]byte{}, eph.PublicKey().Bytes()...), nonce...)
	return aead.Seal(out, nonce, plain, context), nil
}

// OpenSealed opens what SealToPublic sealed to this key for the same context.
func (k *HolderKey) OpenSealed(context, blob []byte) ([]byte, error) {
	const pubLen = 32
	if len(blob) < pubLen {
		return nil, errors.New("ca: sealed value too short")
	}
	ephPub, err := ecdh.X25519().NewPublicKey(blob[:pubLen])
	if err != nil {
		return nil, fmt.Errorf("ca: malformed sealed value: %w", err)
	}
	aead, err := wrapAEAD(k.priv, ephPub, ephPub.Bytes(), k.priv.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(blob) < pubLen+ns {
		return nil, errors.New("ca: sealed value too short")
	}
	plain, err := aead.Open(nil, blob[pubLen:pubLen+ns], blob[pubLen+ns:], context)
	if err != nil {
		return nil, errors.New("ca: this key cannot open the value (sealed to another key, or for another use)")
	}
	return plain, nil
}

func wrapAEAD(priv *ecdh.PrivateKey, peer *ecdh.PublicKey, ephPub, pub []byte) (cipher.AEAD, error) {
	shared, err := priv.ECDH(peer)
	if err != nil {
		return nil, err
	}
	info := append(append([]byte("pi-controller member wrap v1"), ephPub...), pub...)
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
