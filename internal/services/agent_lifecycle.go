package services

import (
	"context"
	"crypto/subtle"
	"fmt"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Bounds for upgrade mode.
const (
	MinMaintenance     = time.Minute
	MaxMaintenance     = 24 * time.Hour
	DefaultMaintenance = 15 * time.Minute
)

// Decommissioner takes a node out of its cluster. *K3sService satisfies it.
type Decommissioner interface {
	Decommission(ctx context.Context, nodeID uint, o DecommissionOptions) error
}

// AgentLifecycle handles what a node's agent tells the control plane about its
// own life: that it is being upgraded, or that it is being uninstalled.
type AgentLifecycle struct {
	events
	replication
	db   *storage.Database
	decm Decommissioner
	now  func() time.Time
}

// NewAgentLifecycle creates the service. decm may be nil when K3s is not
// managed; uninstalling then only forgets the node.
func NewAgentLifecycle(db *storage.Database, decm Decommissioner) *AgentLifecycle {
	return &AgentLifecycle{db: db, decm: decm, now: time.Now}
}

// Authenticate finds the node called name whose agent token is token. Every
// failure looks the same, so the answer does not reveal which node names exist.
func (s *AgentLifecycle) Authenticate(name, token string) (*models.Node, error) {
	var node models.Node
	if name == "" || token == "" || s.db.DB().Where("name = ?", name).First(&node).Error != nil {
		return nil, ErrUnauthorized
	}
	if node.AgentToken == "" || subtle.ConstantTimeCompare([]byte(node.AgentToken), []byte(token)) != 1 {
		return nil, ErrUnauthorized
	}
	return &node, nil
}

// StartMaintenance puts the node in upgrade mode for d: its agent may be down
// until then without the control plane removing the node. A zero d means the
// default.
func (s *AgentLifecycle) StartMaintenance(nodeID uint, d time.Duration) (time.Time, error) {
	if d == 0 {
		d = DefaultMaintenance
	}
	if d < MinMaintenance || d > MaxMaintenance {
		return time.Time{}, fmt.Errorf("%w: upgrade mode lasts between %s and %s", ErrInvalidInput, MinMaintenance, MaxMaintenance)
	}
	until := s.now().Add(d)
	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", nodeID).
		Updates(map[string]interface{}{"maintenance_until": until, "agent_state": AgentStateUpgrading}).Error; err != nil {
		return time.Time{}, err
	}
	if err := s.shareMaintenance(nodeID, &until); err != nil {
		return time.Time{}, err
	}
	s.publishNode(nodeID)
	return until, nil
}

// EndMaintenance leaves upgrade mode. The grace period for a silent agent
// starts again from now, so an agent that is still restarting is not punished.
func (s *AgentLifecycle) EndMaintenance(nodeID uint) error {
	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", nodeID).
		Updates(map[string]interface{}{"maintenance_until": nil, "agent_seen_at": s.now(), "agent_state": AgentStateHealthy}).Error; err != nil {
		return err
	}
	if err := s.shareMaintenance(nodeID, nil); err != nil {
		return err
	}
	s.publishNode(nodeID)
	return nil
}

// Uninstall removes the node for good, on the agent's say-so: it leaves its
// cluster, K3s is removed from it and its record (and GPIO devices) is deleted.
// A server of an active cluster is refused with ErrConflict.
func (s *AgentLifecycle) Uninstall(ctx context.Context, nodeID uint) error {
	if s.decm != nil {
		if err := s.decm.Decommission(ctx, nodeID, DecommissionOptions{AgentReachable: true, WaitForK3s: true}); err != nil {
			return err
		}
	}
	if err := s.removeNodeRecords(nodeID); err != nil {
		return err
	}
	s.publish(TopicNodes, EventNodeDeleted, deletedPayload{ID: nodeID})
	return nil
}

func (s *AgentLifecycle) publishNode(id uint) {
	var n models.Node
	if err := s.db.DB().First(&n, id).Error; err == nil {
		s.publish(TopicNodes, EventNodeUpdated, &n)
	}
}

// removeNodeRecords deletes the node's GPIO devices and the node itself. In a
// fleet the node is removed everywhere. The replicated delete runs outside a
// local transaction, because applying it needs the database too.
func (s *AgentLifecycle) removeNodeRecords(nodeID uint) error {
	if s.repl == nil {
		return s.db.DB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("node_id = ?", nodeID).Delete(&models.GPIODevice{}).Error; err != nil {
				return err
			}
			return tx.Delete(&models.Node{}, nodeID).Error
		})
	}
	var n models.Node
	if err := s.db.DB().Select("id", "mac_address").First(&n, nodeID).Error; err != nil {
		return err
	}
	if err := s.db.DB().Where("node_id = ?", nodeID).Delete(&models.GPIODevice{}).Error; err != nil {
		return err
	}
	return s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeDelete, Key: n.MACAddress})
}

// maintenanceKeyPrefix starts the shared setting that tells every serving node
// a node is in upgrade mode. Whichever node the person talked to records it,
// but the node that watches agents may be another one, and it must not remove a
// node that is being upgraded.
const maintenanceKeyPrefix = "node.maintenance."

// shareMaintenance records, in the fleet, that the node is in upgrade mode
// until the given time, or that it left it. Without replication it does nothing:
// the node's own row already says it.
func (s *AgentLifecycle) shareMaintenance(nodeID uint, until *time.Time) error {
	if s.repl == nil {
		return nil
	}
	var n models.Node
	if err := s.db.DB().Select("mac_address").First(&n, nodeID).Error; err != nil || n.MACAddress == "" {
		return err
	}
	key := maintenanceKeyPrefix + models.CanonicalMAC(n.MACAddress)
	if until == nil {
		return deleteSettings(s.db.DB(), s.repl, key)
	}
	return putSetting(s.db.DB(), s.repl, key, until.UTC().Format(time.RFC3339))
}

// sharedMaintenance returns the upgrade-mode end time the fleet recorded for a
// node, if any.
func sharedMaintenance(db *gorm.DB, mac string) *time.Time {
	if mac == "" {
		return nil
	}
	var st models.Setting
	if db.Where("key = ?", maintenanceKeyPrefix+models.CanonicalMAC(mac)).First(&st).Error != nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339, st.Value)
	if err != nil {
		return nil
	}
	return &t
}
