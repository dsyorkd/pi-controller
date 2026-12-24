package controller

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// servingCertDir is where a node keeps the certificate it made for its own UI,
// under the data directory.
const servingCertDir = "tls"

// ensureServingCert makes sure the API and gRPC servers have a certificate they
// can load, so a node set up with the config `pi install-server` writes starts
// with HTTPS and no file made by hand.
//
//   - Files that are there are used as they are. A machine whose playbook put a
//     certificate at the default paths keeps it, so the pin the desktop app saved
//     stays valid.
//   - Paths somebody set themselves are never replaced. A missing file is an
//     error that names the setting, not a silent fall back to HTTP or to another
//     certificate.
//   - Only when both paths are still the defaults and neither file exists does the
//     node make a self-signed certificate under <data_dir>/tls and use that. It
//     is the same kind of certificate the node agent makes for itself, and the
//     fleet CA's UI certificate (POST /api/v1/ca/ui-cert) can replace it later,
//     keeping its key so the pin does not change.
//
// Turning TLS off (empty paths) is the development setting and is not touched.
func ensureServingCert(cfg *config.Config, log logger.Interface) error {
	type pair struct {
		name          string
		cert, key     *string
		usesDefaults  bool
		explicitEmpty bool
	}
	pairs := []pair{
		{"api", &cfg.API.TLSCertFile, &cfg.API.TLSKeyFile, cfg.API.UsesDefaultTLS(), !cfg.API.IsTLSEnabled()},
		{"grpc", &cfg.GRPC.TLSCertFile, &cfg.GRPC.TLSKeyFile, cfg.GRPC.UsesDefaultTLS(), !cfg.GRPC.IsTLSEnabled()},
	}
	madeCert, madeKey := filepath.Join(cfg.App.DataDir, servingCertDir, "server.crt"), filepath.Join(cfg.App.DataDir, servingCertDir, "server.key")
	announced := false
	for _, p := range pairs {
		if p.explicitEmpty {
			continue
		}
		certOK, keyOK := fileExists(*p.cert), fileExists(*p.key)
		if certOK && keyOK {
			continue
		}
		if !p.usesDefaults || certOK || keyOK {
			return fmt.Errorf("%s.tls_cert_file / %s.tls_key_file: %s", p.name, p.name, missingTLSMessage(*p.cert, *p.key, certOK, keyOK))
		}
		names, ips := serverNames()
		fresh := !fileExists(madeCert)
		fp, err := agent.EnsureServerCert(madeCert, madeKey, names, ips)
		if err != nil {
			return fmt.Errorf("make a TLS certificate for the %s server: %w", p.name, err)
		}
		if !announced {
			announced = true
			msg := "No TLS certificate was configured, so this node uses a self-signed one for its API and UI. " +
				"Browsers will warn about it until you trust it or install one from the fleet CA; set api.tls_cert_file and api.tls_key_file to use your own"
			if fresh {
				msg = "No TLS certificate was configured, so this node made a self-signed one for its API and UI. " +
					"Browsers will warn about it until you trust it or install one from the fleet CA; set api.tls_cert_file and api.tls_key_file to use your own"
			}
			log.WithFields(map[string]interface{}{"cert": madeCert, "pin": fp}).Warn(msg)
		}
		*p.cert, *p.key = madeCert, madeKey
	}
	return nil
}

func missingTLSMessage(cert, key string, certOK, keyOK bool) string {
	var missing []string
	if !certOK {
		missing = append(missing, cert)
	}
	if !keyOK {
		missing = append(missing, key)
	}
	return "cannot start with HTTPS: " + strings.Join(missing, " and ") +
		" not found. Put the files there, change the paths, or remove both settings to let this node make its own certificate. " +
		"The server does not fall back to plain HTTP."
}

// serverNames lists the names and addresses this machine's UI is reached by.
func serverNames() ([]string, []net.IP) {
	names := []string{"localhost"}
	if host, err := os.Hostname(); err == nil && host != "" {
		short := host
		if i := strings.IndexByte(host, '.'); i >= 0 {
			short = host[:i]
		}
		names = append(names, host, short+".local")
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			ips = append(ips, n.IP)
		}
	}
	return dedupeNames(names), ips
}

func dedupeNames(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
