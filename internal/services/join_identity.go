package services

import (
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"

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
	// One spelling per machine, so "AA:BB..." and "aa-bb..." cannot be two nodes
	// or slip past the known-node check.
	hw, err := net.ParseMAC(req.MACAddress)
	if err != nil || len(hw) != 6 {
		return invalid("mac_address %q is not a 6-byte MAC address", req.MACAddress)
	}
	req.MACAddress = hw.String()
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

// registeredByName returns the live node with this name, or nil.
func registeredByName(tx *gorm.DB, name string) (*models.Node, error) {
	var n models.Node
	res := tx.Where("name = ?", name).Limit(1).Find(&n)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, nil
	}
	return &n, nil
}

// checkNameFree refuses a new machine whose name belongs to another node, and says what to do about it.
func checkNameFree(tx *gorm.DB, name string) error {
	other, err := registeredByName(tx, name)
	if err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	return fmt.Errorf("%w: a node named %q is already registered with another MAC address. If this is the same machine with a new network card, or a clone, an admin approves its join request with Replace ticked; if it is another machine, give it another name", ErrAlreadyExists, name)
}

// takeoverByName finds the node a replacement with a new MAC address takes over, when an admin approved that by name.
// It is nil unless the request asks for it, no node has the MAC address, and a live node has the name.
func takeoverByName(tx *gorm.DB, req JoinRequest, existing *models.Node) (*models.Node, error) {
	if !req.ReplaceByName || !req.Replace || req.self || existing != nil {
		return nil, nil
	}
	named, err := registeredByName(tx, req.Name)
	if err != nil || named == nil {
		return nil, err
	}
	if err := checkReplace(named, true, false); err != nil {
		return nil, err
	}
	return named, nil
}

// checkReplace decides whether a join may take over an existing node.
func checkReplace(existing *models.Node, replace, self bool) error {
	if existing == nil || self {
		return nil
	}
	if !replace {
		return fmt.Errorf("%w: this machine is already registered as the node %q. To replace it, ask an admin to tick \"Replace an existing node\" when creating the join token, or to approve your request with Replace ticked in the web UI", ErrConflict, existing.Name)
	}
	if existing.ClusterID != nil && existing.Role == models.NodeRoleMaster {
		return fmt.Errorf("%w: the node %q is a server in a cluster. Remove it from the cluster first, then join again", ErrConflict, existing.Name)
	}
	return nil
}

// replacesNode describes the node a request would take over, for the admin.
func (s *JoinService) replacesNode(db *gorm.DB, mac, name, offered string) *models.ReplacedNode {
	n, err := registeredNode(db, mac)
	if err != nil {
		return nil
	}
	byName := false
	if n == nil {
		// Another machine with this name: approving with Replace would take that node over by name.
		if n, err = registeredByName(db, name); err != nil || n == nil {
			return nil
		}
		byName = true
	}
	out := &models.ReplacedNode{ID: n.ID, Name: n.Name, Role: string(n.Role), ClusterID: n.ClusterID}
	if byName {
		out.ByName, out.MACAddress = true, n.MACAddress
	}
	if s.pins != nil {
		if pinned, ok := s.pins.Pin(n.ID); ok && pinned != offered {
			out.FingerprintChanged = true
		}
	}
	return out
}

// recordPin pins the agent certificate a node offered when it joined. When a
// registered node was replaced by a machine that offered none, the old pin
// would make the new machine fail its certificate check with no explanation,
// so it is cleared (the node stays TLS-only) and the caller is told.
func (s *JoinService) recordPin(nodeID uint, fingerprint string, replaced bool) (cleared bool, err error) {
	if s.pins == nil {
		return false, nil
	}
	if fingerprint != "" {
		if err := s.pins.SetPin(nodeID, fingerprint); err != nil {
			s.log.WithError(err).WithField("node_id", nodeID).Error("Could not record the agent certificate of a node that joined")
			return false, fmt.Errorf("the node joined but its agent certificate could not be recorded; join again: %w", err)
		}
		return false, nil
	}
	if !replaced {
		return false, nil
	}
	// The node itself was marked TLS-only in the replacement write.
	if _, had := s.pins.Pin(nodeID); !had {
		return false, nil
	}
	if err := s.pins.ClearPin(nodeID); err != nil {
		s.log.WithError(err).WithField("node_id", nodeID).Error("Could not clear the old agent certificate of a replaced node")
		return false, nil
	}
	return true, nil
}

// liveToken says whether the join token exists, is unused and has not expired,
// and whether it was issued with allow_replace. Anything that would tell the
// caller about existing nodes (a refusal names the node) must wait until this
// is true: the join endpoint is public.
func liveToken(db *gorm.DB, plain string) (allowReplace, ok bool) {
	var t models.JoinToken
	res := db.Where("token_hash = ? AND used_at IS NULL AND expires_at > ?", hashToken(plain), time.Now()).Limit(1).Find(&t)
	if res.Error != nil || res.RowsAffected != 1 {
		return false, false
	}
	return t.AllowReplace, true
}
