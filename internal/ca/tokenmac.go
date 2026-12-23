package ca

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// A node that enrols proves it holds a one-time token without sending it: it
// sends a MAC over its CSR, keyed with the token's secret half. A token looks
// like <id>.<secret>; only <id> is sent.

// TokenMAC returns the token's id and the MAC to send with csrPEM.
func TokenMAC(token string, csrPEM []byte) (tokenID, mac string, err error) {
	id, secret, ok := strings.Cut(token, ".")
	if !ok || id == "" || secret == "" {
		return "", "", errors.New("ca: not an enrolment token")
	}
	return id, hex.EncodeToString(tokenMAC(id, secret, csrPEM)), nil
}

// CheckTokenMAC reports whether mac proves knowledge of token for csrPEM.
func CheckTokenMAC(token string, csrPEM []byte, mac string) bool {
	id, secret, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(mac)
	return err == nil && hmac.Equal(got, tokenMAC(id, secret, csrPEM))
}

func tokenMAC(id, secret string, csrPEM []byte) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(id + "\n"))
	h.Write(csrPEM)
	return h.Sum(nil)
}
