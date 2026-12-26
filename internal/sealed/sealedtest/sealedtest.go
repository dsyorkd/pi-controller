// Package sealedtest lets a package's tests run with sealing switched on, to prove that nothing in it depends on
// secrets being stored in plain text. Set PI_TEST_SEAL=1 and run the package's tests.
package sealedtest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dsyorkd/pi-controller/internal/sealed"
)

type box struct{ aead cipher.AEAD }

func (b box) SealBound(plain, aad string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return sealed.Prefix + base64.StdEncoding.EncodeToString(b.aead.Seal(nonce, nonce, []byte(plain), []byte(aad))), nil
}

func (b box) OpenBound(v, aad string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, sealed.Prefix))
	if err != nil || len(raw) < b.aead.NonceSize() {
		return "", errors.New("malformed")
	}
	p, err := b.aead.Open(nil, raw[:b.aead.NonceSize()], raw[b.aead.NonceSize():], []byte(aad))
	return string(p), err
}

// Run is for a package's TestMain: it turns sealing on when PI_TEST_SEAL=1 and then runs the tests.
func Run(m *testing.M) int {
	if os.Getenv("PI_TEST_SEAL") == "1" {
		blk, err := aes.NewCipher([]byte(strings.Repeat("k", 32)))
		if err != nil {
			panic(err)
		}
		g, err := cipher.NewGCM(blk)
		if err != nil {
			panic(err)
		}
		sealed.Use(box{g})
	}
	return m.Run()
}
