package services

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// AgentPins keeps the certificate fingerprint each node's agent must present.
// Pins are shared settings, so with replication on every serving node knows
// them. It satisfies agentclient.PinStore.
type AgentPins struct {
	replication
	db *storage.Database
}

// NewAgentPins creates the pin store.
func NewAgentPins(db *storage.Database) *AgentPins { return &AgentPins{db: db} }

// settingKeyIs selects one setting by its key.
const settingKeyIs = "key = ?"

func pinKey(nodeID uint) string { return fmt.Sprintf("agent.pin.%d", nodeID) }

// hadPinKey marks a node that has had a pin at any time. Such a node is never
// reached in plaintext again, even if its pin is later cleared.
func hadPinKey(nodeID uint) string { return fmt.Sprintf("agent.hadpin.%d", nodeID) }

// Pin returns the fingerprint pinned for a node.
func (p *AgentPins) Pin(nodeID uint) (string, bool) {
	var s models.Setting
	if err := p.db.DB().Where(settingKeyIs, pinKey(nodeID)).Limit(1).Find(&s).Error; err != nil || s.Key == "" {
		return "", false
	}
	return s.Value, true
}

// SetPin records the pin for a node, replacing any earlier one.
func (p *AgentPins) SetPin(nodeID uint, fingerprint string) error {
	fp := strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(fingerprint))
	if _, err := hex.DecodeString(fp); err != nil || len(fp) != 64 {
		return fmt.Errorf("%w: an agent certificate fingerprint is 64 hex digits", ErrInvalidInput)
	}
	if err := putSetting(p.db.DB(), p.repl, hadPinKey(nodeID), "1"); err != nil {
		return err
	}
	return putSetting(p.db.DB(), p.repl, pinKey(nodeID), fp)
}

// ClearPin drops a node's pin, for example when an admin confirms replacing the
// node by a machine that offered no certificate. Unlike Forget it keeps the
// record that the node once had a pin, so it does not become eligible for the
// plaintext fallback that only older nodes get.
func (p *AgentPins) ClearPin(nodeID uint) error {
	return deleteSettings(p.db.DB(), p.repl, pinKey(nodeID))
}

// MarkTLSOnly records that a node must never be reached in plaintext, without
// giving it a pin.
func (p *AgentPins) MarkTLSOnly(nodeID uint) error {
	return putSetting(p.db.DB(), p.repl, hadPinKey(nodeID), "1")
}

// hasHadPin reports whether the node has ever been pinned.
func (p *AgentPins) hasHadPin(nodeID uint) bool {
	var s models.Setting
	err := p.db.DB().Where(settingKeyIs, hadPinKey(nodeID)).Limit(1).Find(&s).Error
	return err == nil && s.Key != ""
}

// Forget drops a node's pin, for example when the node is deleted.
func (p *AgentPins) Forget(nodeID uint) error {
	if err := deleteSettings(p.db.DB(), p.repl, hadPinKey(nodeID)); err != nil {
		return err
	}
	return deleteSettings(p.db.DB(), p.repl, pinKey(nodeID))
}

// legacyCutoffKey holds the moment agents started serving TLS, as RFC 3339, or
// "none" on an install that never had a node without it.
const legacyCutoffKey = "agent.legacy_cutoff"

// MarkLegacyCutoff records, once, which nodes are legacy: those registered
// before this moment. Only they may be reached in plaintext (until their agent
// is upgraded). On a fresh install, with no nodes yet, nobody is legacy. Call it
// at start-up, before any node can join.
func (p *AgentPins) MarkLegacyCutoff() error {
	var s models.Setting
	if err := p.db.DB().Where(settingKeyIs, legacyCutoffKey).Limit(1).Find(&s).Error; err != nil {
		return err
	}
	if s.Key != "" {
		return nil
	}
	var nodes int64
	if err := p.db.DB().Model(&models.Node{}).Count(&nodes).Error; err != nil {
		return err
	}
	value := "none"
	if nodes > 0 {
		value = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return putSetting(p.db.DB(), p.repl, legacyCutoffKey, value)
}

// IsLegacy reports whether a node was registered before agents served TLS.
func (p *AgentPins) IsLegacy(n *models.Node) bool {
	var s models.Setting
	if err := p.db.DB().Where(settingKeyIs, legacyCutoffKey).Limit(1).Find(&s).Error; err != nil || s.Key == "" || s.Value == "none" {
		return false
	}
	cutoff, err := time.Parse(time.RFC3339Nano, s.Value)
	if err != nil {
		return false
	}
	return !n.TLSOnly && !n.CreatedAt.IsZero() && n.CreatedAt.Before(cutoff) && !p.hasHadPin(n.ID)
}
