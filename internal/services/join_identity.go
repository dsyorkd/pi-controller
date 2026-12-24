package services

import (
	"encoding/hex"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// What a join may change about a node that is already registered. Nodes are
// matched by MAC address, which anyone on the LAN can read, so a join for a
// known MAC is never silent: it must be asked for outright (the join token was
// issued with allow_replace, or an admin approves with replace), and a node
// that is a server of a cluster has to be taken out of the cluster first.

// SetAgentPins lets joins record the agent certificate fingerprint a node
// offers, so the controller knows it before it first connects.
func (s *JoinService) SetAgentPins(p *AgentPins) { s.pins = p }

// normalizeFingerprint accepts 64 hex digits, with or without colons, in any
// case, and returns them lower-case. Empty stays empty.
func normalizeFingerprint(fp string) (string, error) {
	if fp == "" {
		return "", nil
	}
	n := strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(fp))
	if _, err := hex.DecodeString(n); err != nil || len(n) != 64 {
		return "", invalid("agent_cert_fingerprint must be 64 hex digits (SHA-256)")
	}
	return n, nil
}

// validateJoinFields checks what a node tells the control plane about itself.
// The join endpoints are public, so every field is bounded.
func validateJoinFields(req *JoinRequest) error {
	if err := firstErr(
		checkName("name", req.Name), checkIP(req.IPAddress), checkMAC(req.MACAddress),
		checkLen("architecture", req.Architecture, 50), checkLen("model", req.Model, 100),
		checkLen("serial_number", req.SerialNumber, 100), checkLen("os_version", req.OSVersion, 200),
		checkLen("kernel_version", req.KernelVersion, 200),
		checkPositive("cpu_cores", int64(req.CPUCores), false), checkPositive("memory", req.Memory, false),
	); err != nil {
		return err
	}
	fp, err := normalizeFingerprint(req.AgentCertFingerprint)
	if err != nil {
		return err
	}
	req.AgentCertFingerprint = fp
	return nil
}

// registeredNode returns the live node with this MAC address, or nil.
func registeredNode(tx *gorm.DB, mac string) (*models.Node, error) {
	var n models.Node
	res := tx.Where("mac_address = ?", mac).Limit(1).Find(&n)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, nil
	}
	return &n, nil
}

// checkReplace decides whether a join may take over an existing node.
func checkReplace(existing *models.Node, replace, self bool) error {
	if existing == nil || self {
		return nil
	}
	if !replace {
		return fmt.Errorf("%w: a node with this MAC address is already registered as %q; replacing it needs an explicit confirmation", ErrConflict, existing.Name)
	}
	if existing.ClusterID != nil && existing.Role == models.NodeRoleMaster {
		return fmt.Errorf("%w: %q is a server of a cluster; remove it from the cluster before replacing it", ErrConflict, existing.Name)
	}
	return nil
}

// replacesNode describes the node a request would take over, for the admin.
func (s *JoinService) replacesNode(db *gorm.DB, mac, offered string) *models.ReplacedNode {
	n, err := registeredNode(db, mac)
	if err != nil || n == nil {
		return nil
	}
	out := &models.ReplacedNode{ID: n.ID, Name: n.Name, Role: string(n.Role), ClusterID: n.ClusterID}
	if s.pins != nil {
		if pinned, ok := s.pins.Pin(n.ID); ok && pinned != offered {
			out.FingerprintChanged = true
		}
	}
	return out
}

// recordPin pins the agent certificate a node offered when it joined.
func (s *JoinService) recordPin(nodeID uint, fingerprint string) {
	if fingerprint == "" || s.pins == nil {
		return
	}
	if err := s.pins.SetPin(nodeID, fingerprint); err != nil {
		s.log.WithError(err).WithField("node_id", nodeID).Error("Could not record the agent certificate of a node that joined")
	}
}

// tokenAllowsReplace reports whether the join token was issued with allow_replace.
func tokenAllowsReplace(db *gorm.DB, plain string) bool {
	var t models.JoinToken
	res := db.Where("token_hash = ?", hashToken(plain)).Limit(1).Find(&t)
	return res.Error == nil && res.RowsAffected == 1 && t.AllowReplace
}
