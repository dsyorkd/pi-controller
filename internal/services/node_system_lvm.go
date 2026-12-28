package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// LvmRequest asks for one LVM change on a node: a volume group on unused partitions, a logical volume in a group, or
// a larger logical volume. The plan is made from the first fields; the digest and the tick must come from a plan the
// person has read.
type LvmRequest struct {
	Action     string   `json:"action"`
	Vg         string   `json:"vg"`
	Lv         string   `json:"lv,omitempty"`
	Devices    []string `json:"devices,omitempty"`
	SizeBytes  int64    `json:"size_bytes,omitempty"`
	UseAllFree bool     `json:"use_all_free,omitempty"`
	Fstype     string   `json:"fstype,omitempty"`
	GrowFs     bool     `json:"grow_fs,omitempty"`
	PlanDigest string   `json:"plan_digest,omitempty"`
	Ack        bool     `json:"ack,omitempty"`
}

// LvmPlanView says what an LVM change would do and why it may not be done.
type LvmPlanView struct {
	Action    string   `json:"action"`
	Vg        string   `json:"vg"`
	Lv        string   `json:"lv,omitempty"`
	Summary   string   `json:"summary"`
	Before    string   `json:"before"`
	After     string   `json:"after"`
	Steps     []string `json:"steps"`
	Warnings  []string `json:"warnings"`
	Refusals  []string `json:"refusals"`
	Ids       []string `json:"ids"`
	Digest    string   `json:"digest"`
	SizeBytes int64    `json:"size_bytes,omitempty"`
	NeedsAck  bool     `json:"needs_ack"`
}

// LvmResultView is what was done.
type LvmResultView struct {
	Action  string   `json:"action"`
	Vg      string   `json:"vg"`
	Lv      string   `json:"lv,omitempty"`
	Summary string   `json:"summary"`
	Steps   []string `json:"steps"`
	Undone  bool     `json:"undone"`
}

func (r LvmRequest) pb() *pb.LvmRequest {
	return &pb.LvmRequest{Action: r.Action, Vg: r.Vg, Lv: r.Lv, Devices: append([]string{}, r.Devices...), SizeBytes: r.SizeBytes, UseAllFree: r.UseAllFree,
		Fstype: r.Fstype, GrowFs: r.GrowFs, PlanDigest: r.PlanDigest, Ack: r.Ack}
}

func lvmPlanView(p *pb.LvmPlan) *LvmPlanView {
	return &LvmPlanView{Action: p.Action, Vg: p.Vg, Lv: p.Lv, Summary: p.Summary, Before: p.Before, After: p.After, Steps: append([]string{}, p.Steps...),
		Warnings: append([]string{}, p.Warnings...), Refusals: append([]string{}, p.Refusals...), Ids: append([]string{}, p.Ids...), Digest: p.Digest,
		SizeBytes: p.SizeBytes, NeedsAck: p.NeedsAck}
}

// PlanLvm says what an LVM change would do. Nothing is written.
func (s *NodeSystemService) PlanLvm(ctx context.Context, nodeID uint, req LvmRequest) (*LvmPlanView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	// Only what makes the plan goes to the node; the tick and the digest are for the apply.
	ask := req.pb()
	ask.PlanDigest, ask.Ack = "", false
	p, err := s.agent.PlanLvm(ctx, node, ask)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return lvmPlanView(p), nil
}

// ApplyLvm makes one LVM change after checking the tick and digest against a fresh plan. It is audited with what was
// planned.
func (s *NodeSystemService) ApplyLvm(ctx context.Context, nodeID uint, req LvmRequest, actor string) (*LvmResultView, error) {
	plan, err := s.PlanLvm(ctx, nodeID, req)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) > 0 {
		return nil, fmt.Errorf("%w: LVM is not changed: %s", ErrConflict, strings.Join(plan.Refusals, "; "))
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
	target := plan.Vg
	if plan.Lv != "" {
		target += "/" + plan.Lv
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "disk", Action: "lvm-" + plan.Action, Target: target, Detail: what, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	res, err := s.agent.ApplyLvm(ctx, node, req.pb())
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; LVM may have been changed: "+what
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error() + " (" + what + ")"
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return nil, err
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": what}).Error
	return &LvmResultView{Action: res.Action, Vg: res.Vg, Lv: res.Lv, Summary: res.Summary, Steps: append([]string{}, res.Steps...), Undone: res.Undone}, nil
}
