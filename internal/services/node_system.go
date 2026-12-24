package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// ErrAgentTooOld means the node's agent does not know the request yet.
var ErrAgentTooOld = errors.New("the node's agent is too old for this view")

// SystemAgent is what NodeSystemService needs from a node's agent.
type SystemAgent interface {
	SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
	ServiceAction(ctx context.Context, node *models.Node, unit, action string) (*pb.ServiceInfo, error)
	ServiceLogs(ctx context.Context, node *models.Node, unit string, lines int) ([]string, error)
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

func (s *NodeSystemService) loadNode(id uint) (*models.Node, error) {
	var node models.Node
	if err := s.db.DB().First(&node, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load node: %w", err)
	}
	return &node, nil
}

// systemAgentError turns what the agent answered into the service errors the API
// already maps to HTTP codes. The agent's own wording is kept: it says why.
func systemAgentError(err error) error {
	st, ok := status.FromError(err)
	switch {
	case ok && st.Code() == codes.Unimplemented:
		return ErrAgentTooOld
	case ok && st.Code() == codes.InvalidArgument:
		return fmt.Errorf("%w: %s", ErrInvalidInput, st.Message())
	case ok && st.Code() == codes.FailedPrecondition:
		return fmt.Errorf("%w: %s", ErrConflict, st.Message())
	case ok && st.Code() == codes.NotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, st.Message())
	}
	return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
}

// ServiceAction starts, stops, restarts, enables or disables a systemd
// service on a node. Every attempt is recorded in node_actions: the record is
// written first, so an attempt that never finishes is still on file.
func (s *NodeSystemService) ServiceAction(ctx context.Context, nodeID uint, unit, action, actor string) (*pb.ServiceInfo, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "services", Action: action, Target: unit, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		// No audit trail, no change.
		return nil, fmt.Errorf("record the action: %w", err)
	}
	svc, err := s.agent.ServiceAction(ctx, node, unit, action)
	result, detail := models.NodeActionOK, ""
	if err != nil {
		err = systemAgentError(err)
		result, detail = models.NodeActionFailed, err.Error()
	}
	if uerr := s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error; uerr != nil && err == nil {
		return svc, fmt.Errorf("the action ran but its record could not be updated: %w", uerr)
	}
	return svc, err
}

// ServiceLogs returns the newest journal lines of one service.
func (s *NodeSystemService) ServiceLogs(ctx context.Context, nodeID uint, unit string, lines int) ([]string, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.ServiceLogs(ctx, node, unit, lines)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Actions lists the newest recorded actions on a node.
func (s *NodeSystemService) Actions(nodeID uint, limit int) ([]models.NodeAction, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []models.NodeAction
	if err := s.db.DB().Where("node_id = ?", nodeID).Order("id DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list actions: %w", err)
	}
	return out, nil
}

// Inventory asks the node's agent for its disks, mounts, services, updates,
// time sync and DNS.
func (s *NodeSystemService) Inventory(ctx context.Context, nodeID uint) (*NodeSystemInventory, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	inv, err := s.agent.SystemInventory(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	collected := time.Now().UTC()
	if inv.Timestamp != nil {
		collected = inv.Timestamp.AsTime()
		inv.Timestamp = nil // the API reports it as collected_at
	}
	return &NodeSystemInventory{NodeID: node.ID, CollectedAt: collected, Inventory: inv}, nil
}
