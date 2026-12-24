package services

import (
	"context"
	"fmt"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// BootLineRequest is a change of a node's kernel command line, from the short list the node offers.
type BootLineRequest struct {
	Action  string `json:"action"` // stage, set_permanent, make_permanent, discard, restore_backup
	Setting string `json:"setting,omitempty"`
	Value   string `json:"value,omitempty"`
	Remove  bool   `json:"remove,omitempty"`
	AckRisk bool   `json:"ack_risk,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

// BootLine reads the kernel command line and what can be changed. It only reads, so it is not recorded.
func (s *NodeSystemService) BootLine(ctx context.Context, nodeID uint) (*pb.BootLineView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.GetBootLine(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

var bootLineActions = map[string]bool{"stage": true, "set_permanent": true, "make_permanent": true, "discard": true, "restore_backup": true}

// BootLineAction changes the kernel command line, or what is staged for a one-time boot. Everything that
// writes is recorded before the node is asked, with the setting and the value; a dry run is not.
func (s *NodeSystemService) BootLineAction(ctx context.Context, nodeID uint, req BootLineRequest, actor string) (*pb.BootLineView, error) {
	if !bootLineActions[req.Action] {
		return nil, fmt.Errorf("%w: the action must be stage, set_permanent, make_permanent, discard or restore_backup", ErrInvalidInput)
	}
	if len(req.Setting) > 64 || len(req.Value) > 128 {
		return nil, fmt.Errorf("%w: the setting or value is too long", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	pbReq := &pb.BootLineRequest{Action: req.Action, Setting: req.Setting, Value: req.Value, Remove: req.Remove, AckRisk: req.AckRisk, DryRun: req.DryRun}
	if req.DryRun {
		out, err := s.agent.BootLineAction(ctx, node, pbReq)
		if err != nil {
			return nil, systemAgentError(err)
		}
		return out, nil
	}
	target := req.Setting
	if target == "" {
		target = "kernel command line"
	}
	detail := req.Action
	if req.Setting != "" {
		if req.Remove {
			detail += ": remove " + req.Setting
		} else {
			detail += fmt.Sprintf(": %s = %s", req.Setting, req.Value)
		}
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "boot", Action: req.Action, Target: target, Detail: detail, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	out, err := s.agent.BootLineAction(ctx, node, pbReq)
	if err != nil {
		result, d := models.NodeActionFailed, ""
		if timedOut(err) {
			result, d = models.NodeActionUnknown, "no answer in time; read the node again to see what was done: "+detail
		}
		err = systemAgentError(err)
		if d == "" {
			d = err.Error()
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": d}).Error
		return nil, err
	}
	if out.Before != "" || out.After != "" {
		detail += fmt.Sprintf(" (line before: %s; after: %s)", out.Before, out.After)
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": detail}).Error
	return out, nil
}
