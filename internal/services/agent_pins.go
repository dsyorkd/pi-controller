package services

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// AgentPins keeps the certificate fingerprint each node's agent must present.
// Pins are shared settings, so with replication on every serving node knows
// them. It satisfies agentclient.PinStore.
type AgentPins struct {
	replication
	db     *storage.Database
	notify Notify
	bg     stopper
}

// SetNotify sets where the retry of an unrecorded legacy cutoff reports.
func (p *AgentPins) SetNotify(n Notify) { p.notify = n }

// Close stops the background retry of the legacy cutoff.
func (p *AgentPins) Close() { p.bg.Stop() }

// NewAgentPins creates the pin store.
func NewAgentPins(db *storage.Database) *AgentPins { return &AgentPins{db: db} }

// settingKeyIs selects one setting by its key.
const settingKeyIs = "key = ?"

const (
	pinPrefix    = "agent.pin."
	hadPinPrefix = "agent.hadpin."
)

// subject names a node in the shared settings. Node IDs differ from one fleet
// member to the next, so a node is named by its MAC address, which every member
// agrees on. A node with no MAC address (which only a record made by hand can
// be) falls back to its local ID.
func (p *AgentPins) subject(nodeID uint) string {
	var n models.Node
	if err := p.db.DB().Select("mac_address").Where("id = ?", nodeID).Limit(1).Find(&n).Error; err == nil && n.MACAddress != "" {
		return models.CanonicalMAC(n.MACAddress)
	}
	return fmt.Sprintf("%d", nodeID)
}

func (p *AgentPins) pinKey(nodeID uint) string { return pinPrefix + p.subject(nodeID) }

// hadPinKey marks a node that has had a pin at any time. Such a node is never
// reached in plaintext again, even if its pin is later cleared.
func (p *AgentPins) hadPinKey(nodeID uint) string { return hadPinPrefix + p.subject(nodeID) }

// Pin returns the fingerprint pinned for a node.
func (p *AgentPins) Pin(nodeID uint) (string, bool) {
	var s models.Setting
	if err := p.db.DB().Where(settingKeyIs, p.pinKey(nodeID)).Limit(1).Find(&s).Error; err != nil || s.Key == "" {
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
	if err := putSetting(p.db.DB(), p.repl, p.hadPinKey(nodeID), "1"); err != nil {
		return err
	}
	return putSetting(p.db.DB(), p.repl, p.pinKey(nodeID), fp)
}

// ClearPin drops a node's pin, for example when an admin confirms replacing the
// node by a machine that offered no certificate. Unlike Forget it keeps the
// record that the node once had a pin, so it does not become eligible for the
// plaintext fallback that only older nodes get.
func (p *AgentPins) ClearPin(nodeID uint) error {
	return deleteSettings(p.db.DB(), p.repl, p.pinKey(nodeID))
}

// MarkTLSOnly records that a node must never be reached in plaintext, without
// giving it a pin.
func (p *AgentPins) MarkTLSOnly(nodeID uint) error {
	return putSetting(p.db.DB(), p.repl, p.hadPinKey(nodeID), "1")
}

// hasHadPin reports whether the node has ever been pinned.
func (p *AgentPins) hasHadPin(nodeID uint) bool {
	var s models.Setting
	err := p.db.DB().Where(settingKeyIs, p.hadPinKey(nodeID)).Limit(1).Find(&s).Error
	return err == nil && s.Key != ""
}

// Forget drops a node's pin, for example when the node is deleted.
func (p *AgentPins) Forget(nodeID uint) error {
	if err := deleteSettings(p.db.DB(), p.repl, p.hadPinKey(nodeID)); err != nil {
		return err
	}
	return deleteSettings(p.db.DB(), p.repl, p.pinKey(nodeID))
}

// ForgetMAC drops the pin and had-pin marker kept under a MAC address, for a node whose machine now has another one.
func (p *AgentPins) ForgetMAC(mac string) error {
	m := models.CanonicalMAC(mac)
	return deleteSettings(p.db.DB(), p.repl, hadPinPrefix+m, pinPrefix+m)
}

// MigrateKeys renames pins and had-pin markers that are keyed by a node's local
// ID to the MAC address of that node, keeping every one. It is meant for the
// local database alone: those old keys are only meaningful on the node that
// wrote them, so run it before the fleet's state is shared (with replication on
// it does nothing). A key whose node no longer exists is left as it is.
func (p *AgentPins) MigrateKeys() error {
	if p.repl != nil {
		return nil
	}
	return p.db.DB().Transaction(func(tx *gorm.DB) error {
		for _, prefix := range []string{pinPrefix, hadPinPrefix} {
			var old []models.Setting
			if err := tx.Where("key LIKE ?", prefix+"%").Find(&old).Error; err != nil {
				return err
			}
			for _, s := range old {
				id, err := strconv.ParseUint(strings.TrimPrefix(s.Key, prefix), 10, 64)
				if err != nil {
					continue // already keyed by MAC
				}
				var n models.Node
				if err := tx.Select("mac_address").Where("id = ?", id).Limit(1).Find(&n).Error; err != nil {
					return err
				}
				if n.MACAddress == "" {
					continue
				}
				// An entry already under the MAC key wins: it was written later.
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
					Create(&models.Setting{Key: prefix + models.CanonicalMAC(n.MACAddress), Value: s.Value}).Error; err != nil {
					return err
				}
				if err := tx.Where(settingKeyIs, s.Key).Delete(&models.Setting{}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// legacyCutoffRetry is how often an unrecorded cutoff is tried again.
var legacyCutoffRetry = 5 * time.Second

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
	err := putSetting(p.db.DB(), p.repl, legacyCutoffKey, value)
	var nl replicated.ErrNotLeader
	if !errors.As(err, &nl) || nl.Leader != "" {
		return err
	}
	// No leader to write through: a fleet that is starting together, or a node
	// that joined and is not admitted yet. The cutoff is the moment of this
	// start, kept in value, and it is tried again until it is recorded. Each try
	// reads the local setting first, so a value that arrives through replication
	// (a node joining an existing fleet) wins and is never overwritten. Until it
	// is recorded IsLegacy says "not legacy", which keeps plaintext closed.
	p.notify.say("warn", "The moment agents started requiring TLS is not recorded yet because the fleet has no leader; trying again until it is. Until then no node may be reached in plaintext.")
	p.bg.retry(legacyCutoffRetry, 24*time.Hour, func() bool {
		var cur models.Setting
		if p.db.DB().Where(settingKeyIs, legacyCutoffKey).Limit(1).Find(&cur).Error == nil && cur.Key != "" {
			return true
		}
		return putSetting(p.db.DB(), p.repl, legacyCutoffKey, value) == nil
	}, func(outcome string) {
		switch outcome {
		case "done":
			p.notify.say("info", "The moment agents started requiring TLS is now recorded")
		case "gave up":
			p.notify.say("error", "The moment agents started requiring TLS could not be recorded after a day without a leader; restart this node once the fleet has one")
		}
	})
	return nil
}

// registeredBeforeTLS reports whether the registration alone says the node was added before agents served TLS: it
// was created before the recorded moment and is not marked TLS-only. It does not look at pins.
func (p *AgentPins) registeredBeforeTLS(n *models.Node) bool {
	var s models.Setting
	if err := p.db.DB().Where(settingKeyIs, legacyCutoffKey).Limit(1).Find(&s).Error; err != nil || s.Key == "" || s.Value == "none" {
		return false
	}
	cutoff, err := time.Parse(time.RFC3339Nano, s.Value)
	if err != nil {
		return false
	}
	return !n.TLSOnly && !n.CreatedAt.IsZero() && n.CreatedAt.Before(cutoff)
}

// IsLegacy reports whether a node was registered before agents served TLS and has not been reached over TLS since.
func (p *AgentPins) IsLegacy(n *models.Node) bool {
	return p.registeredBeforeTLS(n) && !p.hasHadPin(n.ID)
}

// UsesSharedToken reports whether a node may be sent the shared default agent token when it has none of its own: it
// was registered before nodes had their own tokens. Unlike IsLegacy it does not change once the node has been
// reached over TLS and pinned, so an upgrade never locks such a node out.
func (p *AgentPins) UsesSharedToken(n *models.Node) bool { return p.registeredBeforeTLS(n) }
