package services

import (
	"github.com/pkg/errors"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// When the fleet shares its state, a node's identity and its cluster
// membership are replicated, and what only this machine can know (status,
// versions, last seen) is written locally.

// shareNode replicates the node's identity and, when withMembership is set,
// which cluster it belongs to and in what role.
func (s *NodeService) shareNode(node *models.Node, withMembership bool) error {
	if node.MACAddress == "" {
		return errors.Wrap(ErrInvalidInput, "a node needs a MAC address to be part of a fleet")
	}
	id := &replicated.NodeIdentity{
		Name: node.Name, IPAddress: node.IPAddress, MACAddress: node.MACAddress, Architecture: node.Architecture,
		Model: node.Model, SerialNumber: node.SerialNumber, CPUCores: node.CPUCores, Memory: node.Memory,
	}
	if !withMembership {
		id.AgentToken = node.AgentToken // an edit never rewrites the agent token
	}
	err := s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeUpsert, Node: id})
	if err != nil || !withMembership {
		return err
	}
	m := replicated.Membership{MAC: node.MACAddress, Role: node.Role, NodeName: node.NodeName, KubeVersion: node.KubeVersion}
	if node.ClusterID != nil {
		var c models.Cluster
		if err := s.db.DB().Select("name").First(&c, *node.ClusterID).Error; err != nil {
			return errors.Wrapf(err, "failed to look up cluster %d", *node.ClusterID)
		}
		m.Cluster = c.Name
	}
	return s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeAssign, Membership: &m})
}

// createReplicated shares a new node and records its local state.
func (s *NodeService) createReplicated(node *models.Node) error {
	withMembership := node.ClusterID != nil || node.Role != models.NodeRoleWorker
	if err := s.shareNode(node, withMembership); err != nil {
		return err
	}
	return s.saveLocalState(node)
}

// updateReplicated shares an edited node, then saves its local-only fields.
func (s *NodeService) updateReplicated(node *models.Node) error {
	if err := s.shareNode(node, true); err != nil {
		return err
	}
	return s.saveLocalState(node)
}

// saveLocalState writes the fields no other node needs, and reloads the row so
// the caller returns what is stored.
func (s *NodeService) saveLocalState(node *models.Node) error {
	err := s.db.DB().Model(&models.Node{}).Where("mac_address = ?", node.MACAddress).Updates(map[string]interface{}{
		"status": node.Status, "os_version": node.OSVersion, "kernel_version": node.KernelVersion,
		"last_seen": node.LastSeen,
	}).Error
	if err != nil {
		return err
	}
	return s.db.DB().Preload("Cluster").Where("mac_address = ?", node.MACAddress).First(node).Error
}

// deleteReplicated removes the node from every serving node.
func (s *NodeService) deleteReplicated(node *models.Node) error {
	if node.MACAddress == "" {
		return errors.Wrap(ErrInvalidInput, "a node needs a MAC address to be part of a fleet")
	}
	return s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeDelete, Key: node.MACAddress})
}
