package services

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// NodeService handles node business logic
type NodeService struct {
	events
	replication
	db     *storage.Database
	logger logger.Interface
	k3s    NodeK3s
}

// NodeK3s joins and removes nodes in a real K3s cluster. When a NodeService
// has none, Provision and Deprovision only update the database.
type NodeK3s interface {
	Join(node *models.Node, cluster *models.Cluster, role models.NodeRole) error
	Remove(node models.Node, clusterID uint)
	RemoveServer(ctx context.Context, nodeID uint, o RemoveServerOptions) (RemoveServerResult, error)
}

// SetK3s makes Provision and Deprovision act on the node's agent too.
func (s *NodeService) SetK3s(k NodeK3s) { s.k3s = k }

// NewNodeService creates a new node service
func NewNodeService(db *storage.Database, logger logger.Interface) *NodeService {
	return &NodeService{
		db:     db,
		logger: logger.WithField("service", "node"),
	}
}

// CreateNodeRequest represents the request to create a node
type CreateNodeRequest struct {
	Name         string          `json:"name" validate:"required,min=1,max=100"`
	IPAddress    string          `json:"ip_address" validate:"required,ip"`
	MACAddress   string          `json:"mac_address" validate:"required,mac"`
	Role         models.NodeRole `json:"role" validate:"required,oneof=master worker"`
	ClusterID    *uint           `json:"cluster_id,omitempty"`
	Architecture string          `json:"architecture" validate:"max=50"`
	Model        string          `json:"model" validate:"max=100"`
	SerialNumber string          `json:"serial_number" validate:"max=100"`
	CPUCores     int             `json:"cpu_cores" validate:"min=1"`
	Memory       int64           `json:"memory" validate:"min=1"`
}

// UpdateNodeRequest represents the request to update a node
type UpdateNodeRequest struct {
	Name          *string            `json:"name,omitempty" validate:"omitempty,min=1,max=100"`
	IPAddress     *string            `json:"ip_address,omitempty" validate:"omitempty,ip"`
	MACAddress    *string            `json:"mac_address,omitempty" validate:"omitempty,mac"`
	Status        *models.NodeStatus `json:"status,omitempty"`
	Role          *models.NodeRole   `json:"role,omitempty" validate:"omitempty,oneof=master worker"`
	ClusterID     *uint              `json:"cluster_id,omitempty"`
	Architecture  *string            `json:"architecture,omitempty" validate:"omitempty,max=50"`
	Model         *string            `json:"model,omitempty" validate:"omitempty,max=100"`
	SerialNumber  *string            `json:"serial_number,omitempty" validate:"omitempty,max=100"`
	CPUCores      *int               `json:"cpu_cores,omitempty" validate:"omitempty,min=1"`
	Memory        *int64             `json:"memory,omitempty" validate:"omitempty,min=1"`
	OSVersion     *string            `json:"os_version,omitempty" validate:"omitempty,max=100"`
	KernelVersion *string            `json:"kernel_version,omitempty" validate:"omitempty,max=100"`
	KubeVersion   *string            `json:"kube_version,omitempty" validate:"omitempty,max=50"`
	NodeName      *string            `json:"node_name,omitempty" validate:"omitempty,max=100"`
}

// ChangesIdentity reports whether applying the request would really change where
// a node is, what it claims to be or where it sits: the fields that decide where
// the controller sends the node's agent token and cluster commands. A client that
// sends the whole record back with unchanged values is not changing them.
func (r UpdateNodeRequest) ChangesIdentity(n *models.Node) bool {
	if r.IPAddress != nil && *r.IPAddress != n.IPAddress {
		return true
	}
	if r.MACAddress != nil && models.CanonicalMAC(*r.MACAddress) != n.MACAddress {
		return true
	}
	if r.Status != nil && *r.Status != n.Status {
		return true
	}
	if r.Role != nil && *r.Role != n.Role {
		return true
	}
	if r.ClusterID != nil && (n.ClusterID == nil || *r.ClusterID != *n.ClusterID) {
		return true
	}
	// The Kubernetes node name is what the controller removes from a cluster, and
	// a clustered node's own name is the fallback for it, so neither may be
	// changed by an operator.
	if r.NodeName != nil && *r.NodeName != n.NodeName {
		return true
	}
	if r.Name != nil && *r.Name != n.Name && n.ClusterID != nil {
		return true
	}
	return false
}

// WithoutIdentity returns the request with the fields ChangesIdentity looks at
// removed. A caller who may not change them sends the stripped request, so a
// change made between the check and the write cannot be overwritten by values
// that were only "unchanged" when they were compared.
func (r UpdateNodeRequest) WithoutIdentity(n *models.Node) UpdateNodeRequest {
	r.IPAddress, r.MACAddress, r.Status, r.Role, r.ClusterID, r.NodeName = nil, nil, nil, nil, nil, nil
	if n.ClusterID != nil {
		r.Name = nil // a clustered node's name is part of its identity
	}
	return r
}

// NodeListOptions represents options for listing nodes
type NodeListOptions struct {
	ClusterID   *uint
	Status      *models.NodeStatus
	Role        *models.NodeRole
	IncludeGPIO bool
	Limit       int
	Offset      int
}

// List returns a paginated list of nodes
func (s *NodeService) List(opts NodeListOptions) ([]models.Node, int64, error) {
	var nodes []models.Node
	var total int64

	query := s.db.DB().Model(&models.Node{})

	// Apply filters
	if opts.ClusterID != nil {
		query = query.Where("cluster_id = ?", *opts.ClusterID)
	}
	if opts.Status != nil {
		query = query.Where("status = ?", *opts.Status)
	}
	if opts.Role != nil {
		query = query.Where("role = ?", *opts.Role)
	}

	// Get total count
	if err := query.Count(&total).Error; err != nil {
		s.logger.WithError(err).Error("Failed to count nodes")
		return nil, 0, errors.Wrapf(err, "failed to count nodes")
	}

	// Apply pagination
	if opts.Limit > 0 {
		query = query.Limit(opts.Limit)
	}
	if opts.Offset > 0 {
		query = query.Offset(opts.Offset)
	}

	// Include relationships
	if opts.IncludeGPIO {
		query = query.Preload("GPIODevices")
	}
	query = query.Preload("Cluster")

	// Execute query
	if err := query.Find(&nodes).Error; err != nil {
		s.logger.WithError(err).Error("Failed to fetch nodes")
		return nil, 0, errors.Wrapf(err, "failed to fetch nodes")
	}

	s.logger.WithFields(map[string]interface{}{
		"count": len(nodes),
		"total": total,
	}).Debug("Fetched nodes")

	return nodes, total, nil
}

// GetByID returns a node by ID
func (s *NodeService) GetByID(id uint, includeGPIO bool) (*models.Node, error) {
	var node models.Node

	query := s.db.DB().Preload("Cluster")
	if includeGPIO {
		query = query.Preload("GPIODevices")
	}

	if err := query.First(&node, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to fetch node")
		return nil, errors.Wrapf(err, "failed to fetch node")
	}

	return &node, nil
}

// GetByName returns a node by name
func (s *NodeService) GetByName(name string) (*models.Node, error) {
	var node models.Node

	if err := s.db.DB().Preload("Cluster").Where("name = ?", name).First(&node).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		s.logger.WithFields(map[string]interface{}{
			"name":  name,
			"error": err,
		}).Error("Failed to fetch node by name")
		return nil, errors.Wrapf(err, "failed to fetch node")
	}

	return &node, nil
}

// GetByIPAddress returns a node by IP address
func (s *NodeService) GetByIPAddress(ipAddress string) (*models.Node, error) {
	var node models.Node

	if err := s.db.DB().Preload("Cluster").Where("ip_address = ?", ipAddress).First(&node).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		s.logger.WithFields(map[string]interface{}{
			"ip_address": ipAddress,
			"error":      err,
		}).Error("Failed to fetch node by IP address")
		return nil, errors.Wrapf(err, "failed to fetch node")
	}

	return &node, nil
}

// Create creates a new node
func (s *NodeService) Create(req CreateNodeRequest) (*models.Node, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	// Check if node with same name already exists
	if _, err := s.GetByName(req.Name); err != ErrNotFound {
		if err == nil {
			return nil, ErrAlreadyExists
		}
		return nil, err
	}

	// Check if node with same IP address already exists
	if _, err := s.GetByIPAddress(req.IPAddress); err != ErrNotFound {
		if err == nil {
			return nil, errors.Wrapf(ErrAlreadyExists, "node with IP address %s already exists", req.IPAddress)
		}
		return nil, err
	}

	// Validate cluster exists if provided
	if req.ClusterID != nil {
		var cluster models.Cluster
		if err := s.db.DB().First(&cluster, *req.ClusterID).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil, errors.Wrapf(ErrNotFound, "cluster with ID %d not found", *req.ClusterID)
			}
			return nil, errors.Wrapf(err, "failed to validate cluster")
		}
	}

	node := models.Node{
		Name:         req.Name,
		IPAddress:    req.IPAddress,
		MACAddress:   req.MACAddress,
		Status:       models.NodeStatusDiscovered,
		Role:         req.Role,
		ClusterID:    req.ClusterID,
		Architecture: req.Architecture,
		Model:        req.Model,
		SerialNumber: req.SerialNumber,
		CPUCores:     req.CPUCores,
		Memory:       req.Memory,
		LastSeen:     time.Now(),
	}

	if err := s.createNode(&node); err != nil {
		s.logger.WithFields(map[string]interface{}{
			"name":  req.Name,
			"error": err,
		}).Error("Failed to create node")
		return nil, errors.Wrapf(err, "failed to create node")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":   node.ID,
		"name": node.Name,
		"ip":   node.IPAddress,
	}).Info("Node created successfully")

	s.publish(TopicNodes, EventNodeCreated, &node)
	return &node, nil
}

// Update updates an existing node
func (s *NodeService) Update(id uint, req UpdateNodeRequest) (*models.Node, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	node, err := s.GetByID(id, false)
	if err != nil {
		return nil, err
	}

	// Check if name is being changed and if new name already exists
	if req.Name != nil && *req.Name != node.Name {
		if _, err := s.GetByName(*req.Name); err != ErrNotFound {
			if err == nil {
				return nil, ErrAlreadyExists
			}
			return nil, err
		}
		node.Name = *req.Name
	}

	// Check if IP address is being changed and if new IP already exists
	if req.IPAddress != nil && *req.IPAddress != node.IPAddress {
		if _, err := s.GetByIPAddress(*req.IPAddress); err != ErrNotFound {
			if err == nil {
				return nil, errors.Wrapf(ErrAlreadyExists, "node with IP address %s already exists", *req.IPAddress)
			}
			return nil, err
		}
		node.IPAddress = *req.IPAddress
	}

	// Validate cluster exists if being changed
	if req.ClusterID != nil && (node.ClusterID == nil || *req.ClusterID != *node.ClusterID) {
		var cluster models.Cluster
		if err := s.db.DB().First(&cluster, *req.ClusterID).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil, errors.Wrapf(ErrNotFound, "cluster with ID %d not found", *req.ClusterID)
			}
			return nil, errors.Wrapf(err, "failed to validate cluster")
		}
		node.ClusterID = req.ClusterID
	}

	// Update fields
	if req.MACAddress != nil {
		node.MACAddress = *req.MACAddress
	}
	if req.Status != nil {
		node.Status = *req.Status
	}
	if req.Role != nil {
		node.Role = *req.Role
	}
	if req.Architecture != nil {
		node.Architecture = *req.Architecture
	}
	if req.Model != nil {
		node.Model = *req.Model
	}
	if req.SerialNumber != nil {
		node.SerialNumber = *req.SerialNumber
	}
	if req.CPUCores != nil {
		node.CPUCores = *req.CPUCores
	}
	if req.Memory != nil {
		node.Memory = *req.Memory
	}
	if req.OSVersion != nil {
		node.OSVersion = *req.OSVersion
	}
	if req.KernelVersion != nil {
		node.KernelVersion = *req.KernelVersion
	}
	if req.KubeVersion != nil {
		node.KubeVersion = *req.KubeVersion
	}
	if req.NodeName != nil {
		node.NodeName = *req.NodeName
	}

	if err := s.saveNode(node); err != nil {
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to update node")
		return nil, errors.Wrapf(err, "failed to update node")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":   node.ID,
		"name": node.Name,
	}).Info("Node updated successfully")

	s.publish(TopicNodes, EventNodeUpdated, node)
	return node, nil
}

// Delete deletes a node
func (s *NodeService) Delete(id uint) error {
	node, err := s.GetByID(id, true)
	if err != nil {
		return err
	}

	// Check if node has GPIO devices
	if len(node.GPIODevices) > 0 {
		return ErrHasAssociatedResources
	}

	if err := s.removeNode(node); err != nil {
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to delete node")
		return errors.Wrapf(err, "failed to delete node")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":   id,
		"name": node.Name,
	}).Info("Node deleted successfully")

	s.publish(TopicNodes, EventNodeDeleted, deletedPayload{ID: id})
	return nil
}

// UpdateLastSeen updates the last seen timestamp for a node
func (s *NodeService) UpdateLastSeen(id uint) error {
	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", id).Update("last_seen", time.Now()).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to update node last seen")
		return errors.Wrapf(err, "failed to update node last seen")
	}

	return nil
}

// GetGPIODevices returns all GPIO devices for a node
func (s *NodeService) GetGPIODevices(nodeID uint) ([]models.GPIODevice, error) {
	node, err := s.GetByID(nodeID, false)
	if err != nil {
		return nil, err
	}

	var devices []models.GPIODevice
	if err := s.db.DB().Where("node_id = ?", node.ID).Find(&devices).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"node_id": nodeID,
			"error":   err,
		}).Error("Failed to fetch node GPIO devices")
		return nil, errors.Wrapf(err, "failed to fetch node GPIO devices")
	}

	return devices, nil
}

// Provision marks a node as being provisioned and updates its cluster
// assignment. With K3s enabled it joins the cluster as a worker.
func (s *NodeService) Provision(id uint, clusterID uint) error {
	return s.ProvisionAs(id, clusterID, models.NodeRoleWorker)
}

// ProvisionAs is Provision with an explicit role. The master role adds the node
// as another control plane server, which needs a multi-server cluster.
func (s *NodeService) ProvisionAs(id uint, clusterID uint, role models.NodeRole) error {
	if role != models.NodeRoleWorker && role != models.NodeRoleMaster {
		return errors.Wrapf(ErrInvalidInput, "role must be worker or master")
	}
	node, err := s.GetByID(id, false)
	if err != nil {
		return err
	}

	// Validate cluster exists
	var cluster models.Cluster
	if err := s.db.DB().First(&cluster, clusterID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return errors.Wrapf(ErrNotFound, "cluster with ID %d not found", clusterID)
		}
		return errors.Wrapf(err, "failed to validate cluster")
	}

	// With K3s enabled, a worker can only join a cluster that is running.
	joinK3s := s.k3s != nil && cluster.IsBootstrapped()
	if s.k3s != nil && !cluster.IsBootstrapped() {
		return errors.Wrapf(ErrConflict, "cluster %q is not active; bootstrap it first", cluster.Name)
	}
	if joinK3s && node.ClusterID != nil && *node.ClusterID == clusterID && node.Status != models.NodeStatusFailed && node.Status != models.NodeStatusDiscovered {
		return errors.Wrapf(ErrConflict, "node %q is already part of this cluster", node.Name)
	}

	// GetByID loads the Cluster association; update only the relevant columns
	// so the node is not re-linked to a stale copy of it.
	previous := map[string]interface{}{
		"status":     node.Status,
		"role":       node.Role,
		"cluster_id": node.ClusterID,
	}
	updates := map[string]interface{}{
		"status":     models.NodeStatusProvisioning,
		"cluster_id": clusterID,
	}
	if joinK3s {
		updates["role"] = role
	}
	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"node_id":    id,
			"cluster_id": clusterID,
			"error":      err,
		}).Error("Failed to provision node")
		return errors.Wrapf(err, "failed to provision node")
	}

	if joinK3s {
		node.ClusterID = &clusterID
		node.Cluster = nil
		if err := s.k3s.Join(node, &cluster, role); err != nil {
			if rerr := s.db.DB().Model(&models.Node{}).Where("id = ?", id).Updates(previous).Error; rerr != nil {
				s.logger.WithError(rerr).Error("Failed to revert node after join error")
			}
			s.publishCurrent(id)
			return err
		}
	}

	s.logger.WithFields(map[string]interface{}{
		"node_id":      id,
		"node_name":    node.Name,
		"cluster_id":   clusterID,
		"cluster_name": cluster.Name,
	}).Info("Node provisioning started")

	s.publishCurrent(id)
	return nil
}

// Deprovision removes a node from its cluster and marks it as discovered
func (s *NodeService) Deprovision(id uint) error {
	node, err := s.GetByID(id, false)
	if err != nil {
		return err
	}

	oldClusterID := node.ClusterID

	if s.k3s != nil && node.IsMaster() && node.Cluster != nil && node.Cluster.MayHaveServer() {
		return errors.Wrapf(ErrConflict, "node %q is a server of cluster %q; removing a server needs server=remove, and is only possible in a high-availability cluster that keeps at least two other servers", node.Name, node.Cluster.Name)
	}
	inCluster := oldClusterID != nil

	// Update node status and remove cluster assignment
	// GetByID loads the Cluster association; saving the whole struct would
	// re-link the node to it, so update only the relevant columns.
	node.Status = models.NodeStatusDiscovered
	node.ClusterID = nil
	node.Cluster = nil
	node.NodeName = ""
	node.KubeVersion = ""

	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", id).Updates(map[string]interface{}{
		"status":       models.NodeStatusDiscovered,
		"cluster_id":   nil,
		"node_name":    "",
		"kube_version": "",
	}).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"node_id": id,
			"error":   err,
		}).Error("Failed to deprovision node")
		return errors.Wrapf(err, "failed to deprovision node")
	}

	s.logger.WithFields(map[string]interface{}{
		"node_id":    id,
		"node_name":  node.Name,
		"cluster_id": oldClusterID,
	}).Info("Node deprovisioned successfully")

	if s.k3s != nil && inCluster {
		s.k3s.Remove(*node, *oldClusterID)
	}

	s.publishCurrent(id)
	return nil
}

// RemoveServer takes a control plane server out of an HA cluster. The cluster
// must keep quorum without it; see K3sService.RemoveServer.
func (s *NodeService) RemoveServer(ctx context.Context, id uint, force bool) (RemoveServerResult, error) {
	if s.k3s == nil {
		return RemoveServerResult{}, errors.Wrapf(ErrConflict, "K3s is not managed here")
	}
	res, err := s.k3s.RemoveServer(ctx, id, RemoveServerOptions{Force: force})
	if err != nil {
		return res, err
	}
	s.publishCurrent(id)
	return res, nil
}

// publishCurrent publishes node.updated with the node as now stored.
func (s *NodeService) publishCurrent(id uint) {
	if s.pub == nil {
		return
	}
	if node, err := s.GetByID(id, false); err == nil {
		s.publish(TopicNodes, EventNodeUpdated, node)
	}
}

// createNode stores a new node, sharing it with the fleet when there is one.
func (s *NodeService) createNode(node *models.Node) error {
	if s.repl != nil {
		return s.createReplicated(node)
	}
	return s.db.DB().Create(node).Error
}

// saveNode stores an edited node, sharing it with the fleet when there is one.
func (s *NodeService) saveNode(node *models.Node) error {
	if s.repl != nil {
		return s.updateReplicated(node)
	}
	// tls_only and agent_token are written only by a join or confirmed
	// replacement, never by an edit that may have read the node before it was replaced.
	return s.db.DB().Omit("tls_only", "agent_token").Save(node).Error
}

// removeNode deletes a node, from the whole fleet when there is one.
func (s *NodeService) removeNode(node *models.Node) error {
	if s.repl != nil {
		// A note that K3s is still to be removed from this machine ends with its
		// membership; it must not outlive it.
		if node.MACAddress != "" {
			if err := deleteSettings(s.db.DB(), s.repl, cleanupKey(node.MACAddress)); err != nil {
				return err
			}
		}
		return s.deleteReplicated(node)
	}
	return s.db.DB().Delete(&models.Node{}, node.ID).Error
}
