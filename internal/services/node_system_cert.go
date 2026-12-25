package services

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"strings"
)

// certRequestPrint is the SHA-256 fingerprint of the certificate a trusted-authority change names: read from the
// pasted PEM for an add, or the fingerprint given for a remove. It is "" when the request has none that can be read.
func certRequestPrint(r SystemChangeRequest) string {
	if r.CertAction == "remove" {
		return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(r.CertFingerprint), ":", ""))
	}
	blk, _ := pem.Decode([]byte(r.CertPEM))
	if blk == nil || blk.Type != "CERTIFICATE" {
		return ""
	}
	sum := sha256.Sum256(blk.Bytes)
	return hex.EncodeToString(sum[:])
}

// certSummaryPrint names the certificate by its fingerprint for the record of the change; the pasted text is not kept
// in the summary.
func certSummaryPrint(r SystemChangeRequest) string {
	if fp := certRequestPrint(r); fp != "" {
		return " (SHA-256 " + fp + ")"
	}
	return ""
}
