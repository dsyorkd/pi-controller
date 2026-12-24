package services

import (
	"context"
	"fmt"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// PiConfigRequest is a change of one hardware setting in a Raspberry Pi's config.txt, from the short list the node offers.
type PiConfigRequest struct {
	Action  string `json:"action"` // stage, set_permanent, make_permanent, discard
	Setting string `json:"setting,omitempty"`
	Value   string `json:"value,omitempty"` // on or off
	AckRisk bool   `json:"ack_risk,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

// PiConfig reads the hardware settings in config.txt. It only reads, so it is not recorded.
func (s *NodeSystemService) PiConfig(ctx context.Context, nodeID uint) (*pb.PiConfigView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.GetPiConfig(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

var piConfigActions = map[string]bool{"stage": true, "set_permanent": true, "make_permanent": true, "discard": true}

// PiConfigAction changes config.txt, or what is staged for a one-time boot. Everything that writes is recorded
// before the node is asked, with the setting and the value; a dry run is not.
func (s *NodeSystemService) PiConfigAction(ctx context.Context, nodeID uint, req PiConfigRequest, actor string) (*pb.PiConfigView, error) {
	if !piConfigActions[req.Action] {
		return nil, fmt.Errorf("%w: the action must be stage, set_permanent, make_permanent or discard", ErrInvalidInput)
	}
	if len(req.Setting) > 64 || len(req.Value) > 16 {
		return nil, fmt.Errorf("%w: the setting or value is too long", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	pbReq := &pb.PiConfigRequest{Action: req.Action, Setting: req.Setting, Value: req.Value, AckRisk: req.AckRisk, DryRun: req.DryRun}
	if req.DryRun {
		out, err := s.agent.PiConfigAction(ctx, node, pbReq)
		if err != nil {
			return nil, systemAgentError(err)
		}
		return out, nil
	}
	target := req.Setting
	if target == "" {
		target = "config.txt"
	}
	detail := req.Action
	if req.Setting != "" {
		detail += fmt.Sprintf(": %s = %s", req.Setting, req.Value)
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "boot", Action: req.Action, Target: target, Detail: detail, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	out, err := s.agent.PiConfigAction(ctx, node, pbReq)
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
	if len(out.Diff) > 0 {
		detail += fmt.Sprintf(" (config.txt lines: %v)", out.Diff)
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": detail}).Error
	return out, nil
}
