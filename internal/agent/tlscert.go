package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File names of the agent's own certificate, kept beside its auth token.
const (
	certFileName = "agent-tls.crt"
	keyFileName  = "agent-tls.key"
)

// EnsureSelfSigned loads the agent's own certificate from dir, making one the
// first time. The controller does not verify it against a CA: it pins its
// fingerprint, learnt at join (or, for agents that were running before, the
// first time it connects). It returns the certificate files and the
// fingerprint to pin.
func EnsureSelfSigned(dir string) (certFile, keyFile, fingerprint string, err error) {
	if dir == "" {
		return "", "", "", errors.New("agent: no directory for the TLS certificate")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", "", err
	}
	certFile = filepath.Join(dir, certFileName)
	keyFile = filepath.Join(dir, keyFileName)
	if _, cerr := os.Stat(certFile); cerr != nil {
		if !os.IsNotExist(cerr) {
			return "", "", "", cerr
		}
		if err := writeSelfSigned(certFile, keyFile); err != nil {
			return "", "", "", err
		}
	}
	fingerprint, err = FingerprintFile(certFile)
	return certFile, keyFile, fingerprint, err
}

// FingerprintFile returns the pin of the first certificate in a PEM file.
func FingerprintFile(certFile string) (string, error) {
	raw, err := os.ReadFile(certFile)
	if err != nil {
		return "", err
	}
	blk, _ := pem.Decode(raw)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return "", fmt.Errorf("agent: %s holds no certificate", certFile)
	}
	return Fingerprint(blk.Bytes), nil
}

// Fingerprint is the lower-case hex SHA-256 of a DER certificate: the value a
// controller pins.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// NormalizeFingerprint lower-cases a fingerprint and drops separators, so a
// pasted value compares equal.
func NormalizeFingerprint(fp string) string {
	return strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(fp))
}

func writeSelfSigned(certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "pi-agent " + host},
		// The pin, not the dates, is what is trusted; the certificate is long
		// lived so that a node nobody touched for years still connects.
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(30, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	// Key first: a certificate without its key would never load.
	if err := writeAtomic(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})); err != nil {
		return err
	}
	return writeAtomic(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
