package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// SystemAgent is what NodeSystemService needs from a node's agent.
type SystemAgent interface {
	SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
}

// NodeSystemInventory is a node's operating system inventory as the API
// returns it.
type NodeSystemInventory struct {
	NodeID      uint                           `json:"node_id"`
	CollectedAt time.Time                      `json:"collected_at"`
	Inventory   *pb.GetSystemInventoryResponse `json:"inventory"`
}

// NodeSystemService reads what is installed and running on a node.
type NodeSystemService struct {
	db    *storage.Database
	agent SystemAgent
}

// NewNodeSystemService creates the service.
func NewNodeSystemService(db *storage.Database, agent SystemAgent) *NodeSystemService {
	return &NodeSystemService{db: db, agent: agent}
}

// Inventory asks the node's agent for its disks, mounts, services, updates,
// time sync and DNS.
func (s *NodeSystemService) Inventory(ctx context.Context, nodeID uint) (*NodeSystemInventory, error) {
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load node: %w", err)
	}
	inv, err := s.agent.SystemInventory(ctx, &node)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}
	collected := time.Now().UTC()
	if inv.Timestamp != nil {
		collected = inv.Timestamp.AsTime()
		inv.Timestamp = nil // the API reports it as collected_at
	}
	return &NodeSystemInventory{NodeID: node.ID, CollectedAt: collected, Inventory: inv}, nil
}
