package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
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

// NewNodeSystemService creates the service. Actions left "started" by a
// controller that stopped mid-call are marked interrupted: nobody is waiting
// for them any more, and the record must not claim they are still running.
func NewNodeSystemService(db *storage.Database, agent SystemAgent) *NodeSystemService {
	s := &NodeSystemService{db: db, agent: agent}
	if err := s.settleOldActions(time.Now()); err != nil {
		log.Printf("node actions: could not settle old records: %v", err)
	}
	return s
}

// packageJobGrace is how long a package job may run before its record is given up on.
const packageJobGrace = 2 * time.Hour

// settleOldActions marks records still "started" from before this start-up.
// Service actions are synchronous, so they were cut off. A package job keeps
// running on its node and is settled when polled, so only an old one is closed,
// as unknown.
func (s *NodeSystemService) settleOldActions(now time.Time) error {
	if err := s.db.DB().Model(&models.NodeAction{}).Where("result = ? AND area <> ?", models.NodeActionStarted, "packages").
		Updates(map[string]any{"result": models.NodeActionInterrupted, "detail": "the controller stopped before the action finished; it may or may not have run"}).Error; err != nil {
		return err
	}
	return s.db.DB().Model(&models.NodeAction{}).Where("result = ? AND area = ? AND created_at < ?", models.NodeActionStarted, "packages", now.Add(-packageJobGrace)).
		Updates(map[string]any{"result": models.NodeActionUnknown, "detail": "the job was never reported finished"}).Error
}

// unitName and serviceActions are checked before anything is recorded, so the
// audit trail never holds arbitrary text from a URL.
var (
	unitName       = regexp.MustCompile(`^[A-Za-z0-9:_.@\\][A-Za-z0-9:_.@\\-]{0,200}\.service$`)
	serviceActions = map[string]bool{"start": true, "stop": true, "restart": true, "enable": true, "disable": true}
)

// timedOut reports whether an agent error means no answer came in time.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	c := status.Code(err)
	return c == codes.DeadlineExceeded || c == codes.Canceled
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
	if !unitName.MatchString(unit) {
		return nil, fmt.Errorf("%w: that is not a valid service name", ErrInvalidInput)
	}
	if !serviceActions[action] {
		return nil, fmt.Errorf("%w: unknown action %q", ErrInvalidInput, action)
	}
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
		result = models.NodeActionFailed
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the action may have run"
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error()
		}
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
