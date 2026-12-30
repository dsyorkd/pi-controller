// Package enroll builds what a machine needs to join the fleet with one
// command: the install script, the control plane's key pin and the command line.
package enroll

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed" // for the install script
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/catrust"
)

// rawScript is install.sh as written, with the shared unit settings still a marker.
//
//go:embed install.sh
var rawScript []byte

// Script is the POSIX shell installer served at /install.sh.
var Script = withServiceSettings(rawScript)

// Arches are the node architectures the installer downloads binaries for.
var Arches = []string{"amd64", "arm64", "armv7"}

const pinPrefix = "sha256//"

// hostPattern allows host names, IPv4 and bracketed IPv6 with an optional port.
// The server URL is pasted into a root shell, so nothing else gets through.
var hostPattern = regexp.MustCompile(`^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9._-]+)(:[0-9]{1,5})?$`)

// Pin returns the public key pin of a certificate, in the form curl's
// --pinnedpubkey accepts.
func Pin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return pinPrefix + base64.StdEncoding.EncodeToString(sum[:])
}

// PinFromFile returns the pin of the first (leaf) certificate in a PEM file.
func PinFromFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read certificate: %w", err)
	}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return "", fmt.Errorf("no certificate in %s", path)
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", fmt.Errorf("parse certificate: %w", err)
		}
		return Pin(cert), nil
	}
}

// PinnedTLSConfig trusts exactly the server holding the pinned key.
func PinnedTLSConfig(pin string) (*tls.Config, error) {
	raw, ok := strings.CutPrefix(pin, pinPrefix)
	sum, err := base64.StdEncoding.DecodeString(raw)
	if !ok || err != nil || len(sum) != sha256.Size {
		return nil, fmt.Errorf("pin must look like %s<base64 sha256>", pinPrefix)
	}
	// Chain and host name checks are replaced by the key comparison, which
	// crypto/tls runs on every handshake, resumed ones included. The one place
	// that switches verification off is catrust.UnverifiedTLS.
	return catrust.UnverifiedTLS(func(leaf []byte) error {
		cert, err := x509.ParseCertificate(leaf)
		if err != nil || Pin(cert) != pin {
			return errors.New("the server's key does not match the pin")
		}
		return nil
	}), nil
}

// ServerURL validates a control plane base URL and normalizes it to
// scheme://host[:port].
func ServerURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !hostPattern.MatchString(u.Host) ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("control plane URL must be http(s)://host[:port], got %q", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// IsLoopback reports whether a URL only reaches the machine it is used on.
func IsLoopback(serverURL string) bool {
	u, err := url.Parse(serverURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified()))
}

// InstallCommand returns the line to paste on a new machine. serverURL must come
// from ServerURL; pin is empty when the control plane's certificate should be
// checked the normal way.
func InstallCommand(serverURL, pin, token string) string {
	curl := "curl -fsSL"
	args := fmt.Sprintf("--server %s --token %s", quote(serverURL), quote(token))
	switch {
	case strings.HasPrefix(serverURL, "http://"):
		args += " --insecure"
	case pin != "":
		curl += " -k --pinnedpubkey " + quote(pin)
		args += " --pin " + quote(pin)
	}
	return fmt.Sprintf("%s %s | sudo sh -s -- %s", curl, quote(serverURL+"/install.sh"), args)
}

// quote makes a value safe as a single shell word.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
