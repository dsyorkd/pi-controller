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

	cluster := &models.Cluster{
		Name:        req.Name,
		Description: req.Description,
		Status:      models.ClusterStatusPending,
	}

	err = s.store.DB().Create(cluster).Error
	if err != nil {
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

	if req.Name != nil {
		cluster.Name = *req.Name
	}
	if req.Description != nil {
		cluster.Description = *req.Description
	}
	if req.Status != nil {
		cluster.Status = *req.Status
	}

	err = s.store.DB().Save(&cluster).Error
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

	err := s.store.DB().Transaction(func(tx *gorm.DB) error {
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
	if err != nil {
		return err
	}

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
