package services

import (
	"encoding/hex"
	"fmt"
	"strings"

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

func pinKey(nodeID uint) string { return fmt.Sprintf("agent.pin.%d", nodeID) }

// Pin returns the fingerprint pinned for a node.
func (p *AgentPins) Pin(nodeID uint) (string, bool) {
	var s models.Setting
	if err := p.db.DB().Where("key = ?", pinKey(nodeID)).Limit(1).Find(&s).Error; err != nil || s.Key == "" {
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
	return putSetting(p.db.DB(), p.repl, pinKey(nodeID), fp)
}

// Forget drops a node's pin, for example when the node is deleted.
func (p *AgentPins) Forget(nodeID uint) error {
	return deleteSettings(p.db.DB(), p.repl, pinKey(nodeID))
}
