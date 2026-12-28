package ca

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
)

// An attestation is the root key's signature over a short statement. Only a
// node that holds the root can make one, and anyone with the root certificate can
// check it, so a record that says "this node holds the root" can be told from
// one a member wrote for itself.

const attestDomain = "pi-controller root attestation v1\x00"

// Attest signs msg with the root key.
func (c *CA) Attest(msg []byte) ([]byte, error) {
	if c.key == nil {
		return nil, ErrPublicOnly
	}
	sum := sha256.Sum256(append([]byte(attestDomain), msg...))
	return ecdsa.SignASN1(rand.Reader, c.key, sum[:])
}

// VerifyAttestation checks sig over msg against the root certificate in DER form.
func VerifyAttestation(rootDER, msg, sig []byte) error {
	cert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		return err
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("ca: the root certificate has no ECDSA key")
	}
	sum := sha256.Sum256(append([]byte(attestDomain), msg...))
	if !ecdsa.VerifyASN1(pub, sum[:], sig) {
		return errors.New("ca: the attestation does not verify against the root")
	}
	return nil
}
