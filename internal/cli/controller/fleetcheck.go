package controller

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// identityWarnWindow is how close to expiry the log starts to say so.
const identityWarnWindow = 30 * 24 * time.Hour

// checkFleetIdentity looks at this node's fleet certificate when replication
// starts, so that a certificate that has run out, is not valid yet, or no longer
// names the address other nodes reach this one at is said out loud instead of
// showing up as peers that silently cannot connect.
//
// A node that holds the fleet's root (the first node) makes a fresh certificate
// itself, because no other node is needed for that. Any other node cannot, and
// is told what to do. The returned text is empty when the identity is fine.
func checkFleetIdentity(cfg *config.Config, id, advertise string, now time.Time, log logger.Interface) string {
	dir := tlsDir(cfg)
	path := filepath.Join(dir, tlsNodeFile)
	raw, err := os.ReadFile(path) //nolint:gosec // fixed name under the configured dir
	if err != nil {
		return ""
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		return ""
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return ""
	}
	problem := identityProblem(cert, id, advertise, now)
	if problem == "" {
		if left := cert.NotAfter.Sub(now); left < identityWarnWindow {
			log.WithField("days_left", int(left.Hours()/24)).Warn("This node's fleet certificate runs out soon; it renews itself through the leader, check GET /api/v1/fleet/identity if it does not")
		}
		return ""
	}
	if caDir := filepath.Join(cfg.App.DataDir, "ca"); cfg.Fleet.Replication.Bootstrap && ca.Exists(caDir) {
		if err := makeFirstIdentity(cfg, dir, id, advertise); err == nil {
			log.WithField("reason", problem).Warn("Made this node a new fleet certificate from the fleet CA it holds")
			return ""
		}
	}
	msg := fmt.Sprintf("this node's fleet certificate cannot be used (%s). Other nodes will refuse it until it is replaced: ask an admin for a new enrolment token "+
		"(POST /api/v1/fleet/enrol-tokens with {\"id\": %q, \"address\": %q}) and run `pi fleet enrol` again", problem, id, advertise)
	log.Error(msg)
	return msg
}

// identityProblem says what is wrong with a node certificate, or returns "".
func identityProblem(cert *x509.Certificate, id, advertise string, now time.Time) string {
	switch {
	case now.After(cert.NotAfter):
		return "it expired on " + cert.NotAfter.UTC().Format(time.RFC3339)
	case now.Before(cert.NotBefore):
		return "it is not valid before " + cert.NotBefore.UTC().Format(time.RFC3339) + "; is this node's clock right?"
	}
	if nodeID, ok := ca.NodeID(cert); !ok || nodeID != id {
		return "it was issued for a different node id"
	}
	host := advertise
	if h, _, err := net.SplitHostPort(advertise); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		for _, c := range cert.IPAddresses {
			if c.Equal(ip) {
				return ""
			}
		}
		return "it does not name this node's address " + host + " (did the address change?)"
	}
	if err := cert.VerifyHostname(host); err != nil {
		return "it does not name this node's address " + host + " (did the address change?)"
	}
	return ""
}
