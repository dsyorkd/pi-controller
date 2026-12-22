package services

import (
	"github.com/pkg/errors"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// When the fleet shares its state, a cluster's definition and which nodes
// belong to it are replicated. Records name each other by cluster name and node
// MAC address, because local database IDs differ between nodes.

// clusterRecord converts a stored cluster into its replicated form.
func clusterRecord(db *gorm.DB, c *models.Cluster) (*replicated.ClusterRecord, error) {
	planned := make([]replicated.PlannedRef, 0, len(c.PlannedNodes))
	for _, p := range c.PlannedNodes {
		var n models.Node
		if err := db.Select("mac_address").First(&n, p.NodeID).Error; err != nil {
			return nil, errors.Wrapf(err, "planned node %d", p.NodeID)
		}
		planned = append(planned, replicated.PlannedRef{MAC: n.MACAddress, Role: p.Role})
	}
	return &replicated.ClusterRecord{
		Name: c.Name, Description: c.Description, Status: c.Status, StatusMessage: c.StatusMessage,
		Version: c.Version, KubeConfig: c.KubeConfig, MasterEndpoint: c.MasterEndpoint, NodeToken: c.NodeToken,
		HA: c.HA, Network: c.Network, PlannedNodes: planned,
	}, nil
}

// shareCluster replicates the cluster's definition.
func shareCluster(db *gorm.DB, r Replicator, c *models.Cluster) error {
	rec, err := clusterRecord(db, c)
	if err != nil {
		return err
	}
	return r.Replicate(replicated.Command{Type: replicated.CmdClusterUpsert, Cluster: rec})
}

// shareClusterByID replicates a cluster after a local column update.
func shareClusterByID(db *gorm.DB, r Replicator, id uint) error {
	var c models.Cluster
	if err := db.First(&c, id).Error; err != nil {
		return err
	}
	return shareCluster(db, r, &c)
}

// shareMembership replicates which cluster a node is in and its role there.
func shareMembership(db *gorm.DB, r Replicator, nodeID uint) error {
	var n models.Node
	if err := db.First(&n, nodeID).Error; err != nil {
		return err
	}
	m := replicated.Membership{MAC: n.MACAddress, Role: n.Role, NodeName: n.NodeName, KubeVersion: n.KubeVersion}
	if n.ClusterID != nil {
		var c models.Cluster
		if err := db.Select("name").First(&c, *n.ClusterID).Error; err != nil {
			return err
		}
		m.Cluster = c.Name
	}
	return r.Replicate(replicated.Command{Type: replicated.CmdNodeAssign, Membership: &m})
}

// membershipColumns are the node columns that belong to the fleet's shared
// state. The rest, such as status, are known only to the node itself.
var membershipColumns = []string{"role", "cluster_id", "node_name", "kube_version"}

func touchesMembership(cols map[string]interface{}) bool {
	for _, c := range membershipColumns {
		if _, ok := cols[c]; ok {
			return true
		}
	}
	return false
}

// createReplicated stores a new cluster through the fleet.
func (s *ClusterService) createReplicated(c *models.Cluster) error {
	if err := shareCluster(s.store.DB(), s.repl, c); err != nil {
		return err
	}
	return s.store.DB().Where("name = ?", c.Name).First(c).Error
}

// updateReplicated stores an edited cluster through the fleet. A rename is
// refused: the name is how the fleet tells clusters apart.
func (s *ClusterService) updateReplicated(c *models.Cluster, oldName string) error {
	if c.Name != oldName {
		return errors.Wrap(ErrInvalidInput, "a cluster cannot be renamed while the fleet shares its state")
	}
	if err := shareCluster(s.store.DB(), s.repl, c); err != nil {
		return err
	}
	return s.store.DB().First(c, c.ID).Error
}

// deleteReplicated removes a cluster everywhere. Its nodes leave it first, so
// their node names and versions clear on every serving node.
func (s *ClusterService) deleteClusterShared(id uint, nodes []models.Node) error {
	var c models.Cluster
	if err := s.store.DB().First(&c, id).Error; err != nil {
		return mapNotFound(err)
	}
	return s.deleteReplicated(&c, nodes)
}

func (s *ClusterService) deleteReplicated(c *models.Cluster, nodes []models.Node) error {
	for _, n := range nodes {
		m := replicated.Membership{MAC: n.MACAddress}
		if err := s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeAssign, Membership: &m}); err != nil {
			return err
		}
	}
	if err := s.repl.Replicate(replicated.Command{Type: replicated.CmdClusterDelete, Key: c.Name}); err != nil {
		return err
	}
	// Status and the rest of a node's local state reset on this node.
	return s.store.DB().Model(&models.Node{}).Where("cluster_id IS NULL AND id IN ?", nodeIDs(nodes)).
		Update("status", models.NodeStatusDiscovered).Error
}

func nodeIDs(nodes []models.Node) []uint {
	ids := make([]uint, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids
}
