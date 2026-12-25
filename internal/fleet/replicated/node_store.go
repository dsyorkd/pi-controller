package replicated

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// NodeIdentity is the part of a node record that is the same on every node:
// who it is and how to reach it. A node is keyed by its MAC address, because
// database IDs are assigned locally and differ between nodes.
//
// Runtime fields (status, last seen, cluster membership) are not replicated
// yet: cluster_id points into the clusters table, which is replicated in a
// later step, and replicating the reference before its target would leave
// dangling cluster IDs on other nodes.
type NodeIdentity struct {
	Name         string `json:"name"`
	IPAddress    string `json:"ip_address"`
	MACAddress   string `json:"mac_address"`
	Architecture string `json:"architecture,omitempty"`
	Model        string `json:"model,omitempty"`
	SerialNumber string `json:"serial_number,omitempty"`
	CPUCores     int    `json:"cpu_cores,omitempty"`
	Memory       int64  `json:"memory,omitempty"`
	AgentToken   string `json:"agent_token,omitempty"`
	// Guard asks the apply step itself to refuse the command when a live node
	// with this MAC address exists, unless Replace is set. Checking here, not
	// only before sending, closes the gap between the check and the log.
	Guard   bool `json:"guard,omitempty"`
	Replace bool `json:"replace,omitempty"`
	// TLSOnly is set on a confirmed replacement, in the same write, so the node
	// is never reached in plaintext. It is sticky and part of snapshots.
	TLSOnly bool `json:"tls_only,omitempty"`
	// ReplaceMAC names the MAC address the node had, when an admin approved a machine with a new MAC address to take
	// over the node of the same name (a new network card, or a clone). It needs Guard and Replace, and the node
	// holding that MAC address must still have this name, so a stale request cannot take over another node.
	ReplaceMAC string `json:"replace_mac,omitempty"`
}

// ErrReplaceTargetChanged is the answer when the node a replacement was approved for is gone or has another name.
var ErrReplaceTargetChanged = errors.New("the node to replace has changed since the request was approved; check it and approve again")

// ErrKnownNode is the answer when a guarded upsert meets a registered node.
var ErrKnownNode = errors.New("a node with this MAC address is already registered")

// NodeStore keeps replicated node identities in a node's SQLite database.
type NodeStore struct{ DB *gorm.DB }

// Apply runs one node command.
func (s NodeStore) Apply(cmd Command) error {
	switch cmd.Type {
	case CmdNodeUpsert:
		if cmd.Node == nil || cmd.Node.MACAddress == "" || cmd.Node.Name == "" {
			return errors.New("node.upsert needs a node with a name and MAC address")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error { return upsertIdentity(tx, *cmd.Node) })
	case CmdNodeDelete:
		if cmd.Key == "" {
			return errors.New("node.delete needs the node's MAC address")
		}
		// Soft delete, like removing a node anywhere else.
		return s.DB.Where(whereMAC, cmd.Key).Delete(&models.Node{}).Error
	default:
		return fmt.Errorf("unknown node command %q", cmd.Type)
	}
}

// upsertIdentity creates the node or updates its identity fields, leaving its
// local runtime fields alone.
func upsertIdentity(tx *gorm.DB, id NodeIdentity) error {
	id.MACAddress = models.CanonicalMAC(id.MACAddress)
	// A removed node's row still holds the unique name and MAC; purge it so
	// the machine, or a replacement under the same name, can come back.
	if err := tx.Unscoped().
		Where("deleted_at IS NOT NULL AND (mac_address = ? OR name = ?)", id.MACAddress, id.Name).
		Delete(&models.Node{}).Error; err != nil {
		return err
	}
	var n models.Node
	err := tx.Where(whereMAC, id.MACAddress).First(&n).Error
	if err == nil && id.Guard && !id.Replace {
		return ErrKnownNode
	}
	if id.ReplaceMAC != "" {
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !id.Guard || !id.Replace || err == nil {
			return ErrKnownNode // asked for a takeover without permission, or the new MAC address is already a node
		}
		// The same node with another network card: its record, and with it its cluster and role, stays.
		old := models.CanonicalMAC(id.ReplaceMAC)
		if lookup := tx.Where(whereMAC, old).First(&n).Error; lookup != nil || n.Name != id.Name {
			return ErrReplaceTargetChanged
		}
		n.MACAddress = id.MACAddress
		err = nil
	}
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		n = models.Node{MACAddress: id.MACAddress, Status: models.NodeStatusDiscovered, Role: models.NodeRoleWorker}
	default:
		return err
	}
	n.Name = id.Name
	n.IPAddress = id.IPAddress
	n.Architecture = id.Architecture
	n.Model = id.Model
	n.SerialNumber = id.SerialNumber
	n.CPUCores = id.CPUCores
	n.Memory = id.Memory
	if id.AgentToken != "" || n.ID == 0 {
		n.AgentToken = id.AgentToken // an empty token (an edit) keeps the stored one
	}
	// Decided here, from the row this node really holds, not from the sender's
	// possibly stale read: a confirmed replacement of an existing node is TLS-only.
	if id.TLSOnly || (err == nil && id.Guard && id.Replace) {
		n.TLSOnly = true
	}
	return tx.Save(&n).Error
}

// Snapshot returns the identity of every live node.
func (s NodeStore) Snapshot() ([]byte, error) {
	var nodes []models.Node
	if err := s.DB.Order("mac_address").Find(&nodes).Error; err != nil {
		return nil, err
	}
	out := make([]NodeIdentity, 0, len(nodes))
	for _, n := range nodes {
		if n.MACAddress == "" {
			continue
		}
		out = append(out, NodeIdentity{
			Name: n.Name, IPAddress: n.IPAddress, MACAddress: n.MACAddress,
			Architecture: n.Architecture, Model: n.Model, SerialNumber: n.SerialNumber,
			CPUCores: n.CPUCores, Memory: n.Memory, AgentToken: n.AgentToken, TLSOnly: n.TLSOnly,
		})
	}
	return json.Marshal(out)
}

// Restore makes this node's set of nodes match the snapshot. Nodes that are in
// it are updated (keeping their local runtime fields); nodes that are not are
// removed.
func (s NodeStore) Restore(data []byte) error {
	var want []NodeIdentity
	if err := json.Unmarshal(data, &want); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		keep := make([]string, 0, len(want))
		for _, id := range want {
			if id.MACAddress == "" || id.Name == "" {
				return errors.New("snapshot has a node without a name or MAC address")
			}
			keep = append(keep, models.CanonicalMAC(id.MACAddress))
		}
		q := tx.Where("mac_address <> ''")
		if len(keep) > 0 {
			q = q.Where("mac_address NOT IN ?", keep)
		}
		if err := q.Delete(&models.Node{}).Error; err != nil {
			return err
		}
		for _, id := range want {
			if err := upsertIdentity(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
