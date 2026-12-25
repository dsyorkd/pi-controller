package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// RaidRequest asks for one RAID (md) change on a node: make an array from unused partitions, add a spare, take a
// member out, replace one, save an array in mdadm.conf, or stop an array. The plan is made from the first fields; the digest and the tick must come from a plan
// the person has read.
type RaidRequest struct {
	Action     string   `json:"action"`
	Array      string   `json:"array"`
	Level      string   `json:"level,omitempty"`
	Devices    []string `json:"devices,omitempty"`
	Device     string   `json:"device,omitempty"`
	NewDevice  string   `json:"new_device,omitempty"`
	PlanDigest string   `json:"plan_digest,omitempty"`
	Ack        bool     `json:"ack,omitempty"`
}

// RaidPlanView says what a RAID change would do and why it may not be done.
type RaidPlanView struct {
	Action    string   `json:"action"`
	Array     string   `json:"array"`
	Summary   string   `json:"summary"`
	Before    string   `json:"before"`
	After     string   `json:"after"`
	Steps     []string `json:"steps"`
	Warnings  []string `json:"warnings"`
	Refusals  []string `json:"refusals"`
	Ids       []string `json:"ids"`
	Digest    string   `json:"digest"`
	SizeBytes int64    `json:"size_bytes,omitempty"`
}

// RaidResultView is what was done.
type RaidResultView struct {
	Action  string   `json:"action"`
	Array   string   `json:"array"`
	Summary string   `json:"summary"`
	Steps   []string `json:"steps"`
	Undone  bool     `json:"undone"`
}

func (r RaidRequest) pb() *pb.RaidRequest {
	return &pb.RaidRequest{Action: r.Action, Array: r.Array, Level: r.Level, Devices: append([]string{}, r.Devices...), Device: r.Device, NewDevice: r.NewDevice, PlanDigest: r.PlanDigest, Ack: r.Ack}
}

func raidPlanView(p *pb.RaidPlan) *RaidPlanView {
	return &RaidPlanView{Action: p.Action, Array: p.Array, Summary: p.Summary, Before: p.Before, After: p.After, Steps: append([]string{}, p.Steps...),
		Warnings: append([]string{}, p.Warnings...), Refusals: append([]string{}, p.Refusals...), Ids: append([]string{}, p.Ids...), Digest: p.Digest, SizeBytes: p.SizeBytes}
}

// PlanRaid says what a RAID change would do. Nothing is written.
func (s *NodeSystemService) PlanRaid(ctx context.Context, nodeID uint, req RaidRequest) (*RaidPlanView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	// Only what makes the plan goes to the node; the tick and the digest are for the apply.
	ask := req.pb()
	ask.PlanDigest, ask.Ack = "", false
	p, err := s.agent.PlanRaid(ctx, node, ask)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return raidPlanView(p), nil
}

// ApplyRaid makes one RAID change after checking the tick and digest against a fresh plan. It is audited with what
// was planned.
func (s *NodeSystemService) ApplyRaid(ctx context.Context, nodeID uint, req RaidRequest, actor string) (*RaidResultView, error) {
	plan, err := s.PlanRaid(ctx, nodeID, req)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) > 0 {
		return nil, fmt.Errorf("%w: RAID is not changed: %s", ErrConflict, strings.Join(plan.Refusals, "; "))
	}
	if !req.Ack {
		return nil, fmt.Errorf("%w: confirm the plan first", ErrInvalidInput)
	}
	if req.PlanDigest != plan.Digest {
		return nil, fmt.Errorf("%w: the node changed since you looked, read the plan again", ErrConflict)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	what := fmt.Sprintf("%s (before: %s; after: %s; %s)", plan.Summary, plan.Before, plan.After, strings.Join(plan.Ids, "; "))
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "disk", Action: "raid-" + plan.Action, Target: plan.Array, Detail: what, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	res, err := s.agent.ApplyRaid(ctx, node, req.pb())
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; RAID may have been changed: "+what
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error() + " (" + what + ")"
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return nil, err
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": what}).Error
	return &RaidResultView{Action: res.Action, Array: res.Array, Summary: res.Summary, Steps: append([]string{}, res.Steps...), Undone: res.Undone}, nil
}
