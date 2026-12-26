package replicated

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
)

// References between records use natural keys, never database IDs, because IDs
// are assigned locally and differ between nodes: a cluster is named, a node is
// its MAC address. Each node turns the key back into its own local ID when it
// applies a command.

// PlannedRef is a node chosen for a cluster, by MAC address.
type PlannedRef struct {
	MAC  string          `json:"mac"`
	Role models.NodeRole `json:"role"`
}

// ClusterRecord is a cluster as shared by the fleet, keyed by name.
type ClusterRecord struct {
	Name           string                `json:"name"`
	Description    string                `json:"description,omitempty"`
	Status         models.ClusterStatus  `json:"status,omitempty"`
	StatusMessage  string                `json:"status_message,omitempty"`
	Version        string                `json:"version,omitempty"`
	KubeConfig     string                `json:"kube_config,omitempty"`
	MasterEndpoint string                `json:"master_endpoint,omitempty"`
	NodeToken      string                `json:"node_token,omitempty"`
	HA             bool                  `json:"ha,omitempty"`
	Network        models.ClusterNetwork `json:"network"`
	PlannedNodes   []PlannedRef          `json:"planned_nodes,omitempty"`
}

// Membership says which cluster a node belongs to, and in what role. An empty
// Cluster removes the node from its cluster.
type Membership struct {
	MAC         string          `json:"mac"`
	Cluster     string          `json:"cluster,omitempty"`
	Role        models.NodeRole `json:"role,omitempty"`
	NodeName    string          `json:"node_name,omitempty"`
	KubeVersion string          `json:"kube_version,omitempty"`
}

// ClusterStore keeps replicated clusters, and which nodes belong to them.
type ClusterStore struct{ DB *gorm.DB }

// Apply runs one cluster or membership command.
func (s ClusterStore) Apply(cmd Command) error {
	switch cmd.Type {
	case CmdClusterUpsert:
		if cmd.Cluster == nil || cmd.Cluster.Name == "" {
			return errors.New("cluster.upsert needs a cluster with a name")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error { return upsertCluster(tx, *cmd.Cluster) })
	case CmdClusterDelete:
		if cmd.Key == "" {
			return errors.New("cluster.delete needs the cluster's name")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error {
			var c models.Cluster
			if err := tx.Where(whereName, cmd.Key).First(&c).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil // already gone: deleting twice is the same as once
				}
				return err
			}
			// Nodes leave the cluster with it.
			if err := tx.Model(&models.Node{}).Where("cluster_id = ?", c.ID).Update("cluster_id", nil).Error; err != nil {
				return err
			}
			return tx.Delete(&c).Error
		})
	case CmdNodeAssign:
		if cmd.Membership == nil || cmd.Membership.MAC == "" {
			return errors.New("node.assign needs a node's MAC address")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error { return assign(tx, *cmd.Membership) })
	default:
		return fmt.Errorf("unknown cluster command %q", cmd.Type)
	}
}

func upsertCluster(tx *gorm.DB, r ClusterRecord) error {
	unwrapCluster(&r)
	// A removed cluster's row still holds the unique name.
	if err := tx.Unscoped().Where("deleted_at IS NOT NULL AND name = ?", r.Name).Delete(&models.Cluster{}).Error; err != nil {
		return err
	}
	planned := make([]models.PlannedNode, 0, len(r.PlannedNodes))
	for _, p := range r.PlannedNodes {
		var n models.Node
		if err := tx.Select("id").Where(whereMAC, p.MAC).First(&n).Error; err != nil {
			return fmt.Errorf("planned node %s is not in the fleet: %w", p.MAC, err)
		}
		planned = append(planned, models.PlannedNode{NodeID: n.ID, Role: p.Role})
	}
	var c models.Cluster
	err := tx.Where(whereName, r.Name).First(&c).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	c.Name, c.Description, c.Status, c.StatusMessage, c.Version = r.Name, r.Description, r.Status, r.StatusMessage, r.Version
	c.KubeConfig, c.MasterEndpoint, c.NodeToken, c.HA, c.Network, c.PlannedNodes = r.KubeConfig, r.MasterEndpoint, r.NodeToken, r.HA, r.Network, planned
	if c.Status == "" {
		c.Status = models.ClusterStatusPending
	}
	return tx.Save(&c).Error
}

func assign(tx *gorm.DB, m Membership) error {
	var n models.Node
	if err := tx.Where(whereMAC, m.MAC).First(&n).Error; err != nil {
		return fmt.Errorf("node %s is not in the fleet: %w", m.MAC, err)
	}
	updates := map[string]interface{}{"node_name": m.NodeName, "kube_version": m.KubeVersion}
	if m.Cluster == "" {
		updates["cluster_id"] = nil
	} else {
		var c models.Cluster
		if err := tx.Select("id").Where(whereName, m.Cluster).First(&c).Error; err != nil {
			return fmt.Errorf("cluster %q is not in the fleet: %w", m.Cluster, err)
		}
		updates["cluster_id"] = c.ID
		if m.Role != "" {
			updates["role"] = m.Role
		}
	}
	return tx.Model(&models.Node{}).Where("id = ?", n.ID).Updates(updates).Error
}

type clusterSnapshot struct {
	Clusters    []ClusterRecord `json:"clusters"`
	Memberships []Membership    `json:"memberships"`
}

// Snapshot returns every cluster and every node's membership.
func (s ClusterStore) Snapshot() ([]byte, error) {
	var clusters []models.Cluster
	if err := s.DB.Order("name").Find(&clusters).Error; err != nil {
		return nil, err
	}
	var nodes []models.Node
	if err := s.DB.Order("mac_address").Find(&nodes).Error; err != nil {
		return nil, err
	}
	macByID := map[uint]string{}
	for _, n := range nodes {
		macByID[n.ID] = n.MACAddress
	}
	nameByID := map[uint]string{}
	snap := clusterSnapshot{Clusters: []ClusterRecord{}, Memberships: []Membership{}}
	for _, c := range clusters {
		nameByID[c.ID] = c.Name
		kube, err := recordSecret(s.DB, secretRef{"clusters", "kube_config", sealed.KindCluster, c.Name, c.ID, c.SecretUnreadable}, c.KubeConfig)
		if err != nil {
			return nil, err
		}
		nodeToken, err := recordSecret(s.DB, secretRef{"clusters", "node_token", sealed.KindCluster, c.Name, c.ID, c.SecretUnreadable}, c.NodeToken)
		if err != nil {
			return nil, err
		}
		rec := ClusterRecord{
			Name: c.Name, Description: c.Description, Status: c.Status, StatusMessage: c.StatusMessage,
			Version: c.Version, KubeConfig: kube, MasterEndpoint: c.MasterEndpoint,
			NodeToken: nodeToken, HA: c.HA, Network: c.Network,
		}
		for _, p := range c.PlannedNodes {
			if mac, ok := macByID[p.NodeID]; ok {
				rec.PlannedNodes = append(rec.PlannedNodes, PlannedRef{MAC: mac, Role: p.Role})
			}
		}
		snap.Clusters = append(snap.Clusters, rec)
	}
	for _, n := range nodes {
		if n.MACAddress == "" || n.ClusterID == nil {
			continue
		}
		if name, ok := nameByID[*n.ClusterID]; ok {
			snap.Memberships = append(snap.Memberships, Membership{MAC: n.MACAddress, Cluster: name, Role: n.Role, NodeName: n.NodeName, KubeVersion: n.KubeVersion})
		}
	}
	return json.Marshal(snap)
}

// Restore makes this node's clusters and memberships match the snapshot. The
// nodes it refers to must already be restored.
func (s ClusterStore) Restore(data []byte) error {
	var snap clusterSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		// Nobody is in a cluster until the snapshot says so.
		if err := tx.Model(&models.Node{}).Where("cluster_id IS NOT NULL").Update("cluster_id", nil).Error; err != nil {
			return err
		}
		names := make([]string, 0, len(snap.Clusters))
		for _, c := range snap.Clusters {
			names = append(names, c.Name)
		}
		q := tx.Where("1 = 1")
		if len(names) > 0 {
			q = tx.Where("name NOT IN ?", names)
		}
		if err := q.Delete(&models.Cluster{}).Error; err != nil {
			return err
		}
		for _, c := range snap.Clusters {
			if err := upsertCluster(tx, c); err != nil {
				return err
			}
		}
		for _, m := range snap.Memberships {
			if err := assign(tx, m); err != nil {
				return err
			}
		}
		return nil
	})
}
