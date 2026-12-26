package services

import (
	"regexp"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

var validResourceName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ClusterService is the service for managing clusters
type ClusterService struct {
	events
	replication
	store *storage.Database
	log   logger.Interface

	teardown ClusterTeardown
}

// NewClusterService creates a new ClusterService
func NewClusterService(store *storage.Database, log logger.Interface) *ClusterService {
	return &ClusterService{
		store: store,
		log:   log,
	}
}

// CreateClusterRequest is the request to create a cluster
type CreateClusterRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`

	// Everything below is optional. Network sets the pod/service networking,
	// Nodes assigns nodes (with a role each) before K3s is installed, Version
	// pins K3s, and HA starts a multi-server cluster; assigning more than one
	// control plane node implies HA.
	Network *models.ClusterNetwork `json:"network"`
	Nodes   []ClusterNodeRequest   `json:"nodes"`
	Version string                 `json:"version"`
	HA      bool                   `json:"ha"`
	// Start installs K3s on the first control plane node right away; the other
	// assigned nodes follow once it is running. Needs at least one master.
	Start bool `json:"start"`
}

// ClusterNodeRequest assigns a node to a new cluster. Role is "worker" (the
// default) or "master" for a control plane server.
type ClusterNodeRequest struct {
	NodeID uint   `json:"node_id"`
	Role   string `json:"role"`
}

// planNodes validates the nodes chosen for a new cluster and returns them as a plan.
func (s *ClusterService) planNodes(reqs []ClusterNodeRequest, network models.ClusterNetwork) ([]models.PlannedNode, error) {
	seen := map[uint]bool{}
	var plan []models.PlannedNode
	for _, r := range reqs {
		role := models.NodeRole(r.Role)
		if r.Role == "" {
			role = models.NodeRoleWorker
		}
		if role != models.NodeRoleWorker && role != models.NodeRoleMaster {
			return nil, errors.Wrapf(ErrInvalidInput, "node %d: role must be worker or master", r.NodeID)
		}
		if seen[r.NodeID] {
			return nil, errors.Wrapf(ErrInvalidInput, "node %d is listed twice", r.NodeID)
		}
		seen[r.NodeID] = true

		var node models.Node
		if err := s.store.DB().First(&node, r.NodeID).Error; err != nil {
			return nil, errors.Wrapf(mapNotFound(err), "node %d", r.NodeID)
		}
		if node.AgentToken == "" {
			return nil, errors.Wrapf(ErrInvalidInput, "node %q has not joined (no agent token)", node.Name)
		}
		if node.ClusterID != nil {
			return nil, errors.Wrapf(ErrConflict, "node %q already belongs to a cluster", node.Name)
		}
		if cidr, hit := network.OverlapsHost(node.IPAddress); hit {
			return nil, errors.Wrapf(ErrInvalidInput, "node %q (%s) sits inside %s, which the cluster would use for pods or services; pick other CIDRs", node.Name, node.IPAddress, cidr)
		}
		plan = append(plan, models.PlannedNode{NodeID: r.NodeID, Role: role})
	}
	return plan, nil
}

// firstMaster returns the control plane node a plan starts from.
func firstMaster(plan []models.PlannedNode) (uint, bool) {
	for _, p := range plan {
		if p.Role == models.NodeRoleMaster {
			return p.NodeID, true
		}
	}
	return 0, false
}

// Create creates a new cluster
func (s *ClusterService) Create(req CreateClusterRequest) (*models.Cluster, error) {
	if req.Name == "" {
		return nil, errors.Wrapf(ErrInvalidInput, "name is required")
	}
	if !validResourceName.MatchString(req.Name) || len(req.Name) > 63 {
		return nil, errors.Wrapf(ErrInvalidInput, "name must be 1-63 characters of letters, digits, dots, hyphens or underscores")
	}

	// Check for duplicate name
	existing, err := s.GetByName(req.Name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if existing != nil {
		return nil, errors.Wrapf(ErrAlreadyExists, "cluster name already exists")
	}

	var network models.ClusterNetwork
	if req.Network != nil {
		network = req.Network.Normalize()
		if err := network.Validate(); err != nil {
			return nil, errors.Wrapf(ErrInvalidInput, "network: %v", err)
		}
	}
	plan, err := s.planNodes(req.Nodes, network)
	if err != nil {
		return nil, err
	}
	masters := 0
	for _, p := range plan {
		if p.Role == models.NodeRoleMaster {
			masters++
		}
	}
	if req.Start && masters == 0 {
		return nil, errors.Wrapf(ErrInvalidInput, "start needs a control plane (master) node to install on")
	}
	if len(plan) > 0 && masters == 0 {
		return nil, errors.Wrapf(ErrInvalidInput, "assign at least one control plane (master) node, or leave the nodes out")
	}

	cluster := &models.Cluster{
		Name:         req.Name,
		Description:  req.Description,
		Status:       models.ClusterStatusPending,
		Network:      network,
		PlannedNodes: plan,
		Version:      req.Version,
		HA:           req.HA || masters > 1,
	}

	if err = s.storeNew(cluster); err != nil {
		return nil, err
	}

	s.publish(TopicClusters, EventClusterCreated, cluster)
	return cluster, nil
}

// UpdateClusterRequest is the request to update a cluster
type UpdateClusterRequest struct {
	Name        *string               `json:"name"`
	Description *string               `json:"description"`
	Status      *models.ClusterStatus `json:"status"`
}

// Update updates a cluster
func (s *ClusterService) Update(id uint, req UpdateClusterRequest) (*models.Cluster, error) {
	var cluster models.Cluster
	err := s.store.DB().First(&cluster, id).Error
	if err != nil {
		return nil, mapNotFound(err)
	}

	oldName := cluster.Name
	if req.Name != nil {
		if !validResourceName.MatchString(*req.Name) || len(*req.Name) > 63 {
			return nil, errors.Wrapf(ErrInvalidInput, "name must be 1-63 characters of letters, digits, dots, hyphens or underscores")
		}
		cluster.Name = *req.Name
	}
	if req.Description != nil {
		cluster.Description = *req.Description
	}
	if req.Status != nil && *req.Status != cluster.Status {
		// Lifecycle states belong to the K3s service and the monitor; a client
		// may only move a running cluster in and out of maintenance.
		from, to := cluster.Status, *req.Status
		okMove := (from == models.ClusterStatusActive && to == models.ClusterStatusMaintenance) ||
			(from == models.ClusterStatusMaintenance && to == models.ClusterStatusActive)
		if !okMove {
			return nil, errors.Wrapf(ErrInvalidInput, "cluster status cannot be changed from %q to %q", from, to)
		}
		cluster.Status = to
	}

	if s.repl != nil {
		err = s.updateReplicated(&cluster, oldName)
	} else {
		err = s.store.DB().Save(&cluster).Error
	}
	if err != nil {
		return nil, err
	}

	s.publish(TopicClusters, EventClusterUpdated, &cluster)
	return &cluster, nil
}

// ClusterTeardown stops K3s on the nodes of a deleted cluster. *K3sService
// satisfies it.
type ClusterTeardown interface {
	Teardown(nodes []models.Node)
}

// SetTeardown makes Delete stop K3s on the cluster's nodes. Without it a
// deleted cluster's nodes keep running K3s.
func (s *ClusterService) SetTeardown(t ClusterTeardown) { s.teardown = t }

// Delete deletes a cluster. Its nodes are unlinked so they can join another
// cluster, and K3s is stopped on them (servers included).
func (s *ClusterService) Delete(id uint) error {
	var nodes []models.Node
	if err := s.store.DB().Where("cluster_id = ?", id).Find(&nodes).Error; err != nil {
		return err
	}

	var err error
	if s.repl != nil {
		err = s.deleteClusterShared(id, nodes)
	} else {
		err = s.deleteClusterLocal(id)
	}
	if err != nil {
		return err
	}
	return s.finishDelete(id, nodes)
}

// deleteClusterLocal removes the cluster and unlinks its nodes in one transaction.
func (s *ClusterService) deleteClusterLocal(id uint) error {
	return s.store.DB().Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&models.Cluster{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return tx.Model(&models.Node{}).Where("cluster_id = ?", id).Updates(map[string]interface{}{
			"status":       models.NodeStatusDiscovered,
			"cluster_id":   nil,
			"node_name":    "",
			"kube_version": "",
		}).Error
	})
}

// finishDelete stops K3s on the cluster's nodes and announces the change.
func (s *ClusterService) finishDelete(id uint, nodes []models.Node) error {
	if s.teardown != nil && len(nodes) > 0 {
		s.teardown.Teardown(nodes)
	}
	for _, n := range nodes {
		var fresh models.Node
		if err := s.store.DB().First(&fresh, n.ID).Error; err == nil {
			s.publish(TopicNodes, EventNodeUpdated, &fresh)
		}
	}
	s.publish(TopicClusters, EventClusterDeleted, deletedPayload{ID: id})
	return nil
}

// ClusterListOptions is the options for listing clusters
type ClusterListOptions struct {
	Status *models.ClusterStatus `json:"status"`
	Limit  int                   `json:"limit"`
	Offset int                   `json:"offset"`
}

// List lists clusters
func (s *ClusterService) List(opts ClusterListOptions) ([]models.Cluster, int64, error) {
	query := s.store.DB().Model(&models.Cluster{})
	if opts.Status != nil {
		query = query.Where("status = ?", *opts.Status)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	if opts.Limit > 0 {
		query = query.Limit(opts.Limit)
	}
	if opts.Offset > 0 {
		query = query.Offset(opts.Offset)
	}

	var clusters []models.Cluster
	if err := query.Find(&clusters).Error; err != nil {
		return nil, 0, err
	}

	return clusters, total, nil
}

// GetByID gets a cluster by ID
func (s *ClusterService) GetByID(id uint) (*models.Cluster, error) {
	var cluster models.Cluster
	err := s.store.DB().First(&cluster, id).Error
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &cluster, nil
}

// GetByName gets a cluster by name
func (s *ClusterService) GetByName(name string) (*models.Cluster, error) {
	var cluster models.Cluster
	err := s.store.DB().Where("name = ?", name).First(&cluster).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &cluster, nil
}

// GetNodes retrieves all nodes for a given cluster ID
func (s *ClusterService) GetNodes(clusterID uint) ([]models.Node, error) {
	var nodes []models.Node
	err := s.store.DB().Where("cluster_id = ?", clusterID).Find(&nodes).Error
	if err != nil {
		return nil, err
	}
	return nodes, nil
}

// GetStatus retrieves the status of a cluster
func (s *ClusterService) GetStatus(id uint) (models.ClusterStatus, error) {
	var cluster models.Cluster
	err := s.store.DB().First(&cluster, id).Error
	if err != nil {
		return "", mapNotFound(err)
	}
	return cluster.Status, nil
}

// mapNotFound converts gorm's record-not-found error to the service ErrNotFound.
func mapNotFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// storeNew saves a new cluster, through the fleet when there is one.
func (s *ClusterService) storeNew(c *models.Cluster) error {
	if s.repl != nil {
		return s.createReplicated(c)
	}
	// A deleted cluster's row stays behind (a soft delete) and still holds the unique name, which would turn building
	// the same cluster again after a failed attempt into a "UNIQUE constraint failed" 500. Clear that row first, as the
	// replicated path does.
	return s.store.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Where("deleted_at IS NOT NULL AND name = ?", c.Name).Delete(&models.Cluster{}).Error; err != nil {
			return err
		}
		return tx.Create(c).Error
	})
}
