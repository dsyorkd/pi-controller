package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// PartitionRequest asks for one partition change on a node's disk: add a partition in free space, rename one, or set
// its type. The plan is made from the first fields; the serial number, the digest and the tick must come from a plan
// the person has read.
type PartitionRequest struct {
	Action        string `json:"action"`
	Disk          string `json:"disk"`
	Number        int32  `json:"number,omitempty"`
	GapStartBytes int64  `json:"gap_start_bytes,omitempty"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
	Label         string `json:"label,omitempty"`
	TypeID        string `json:"type_id,omitempty"`
	Serial        string `json:"serial,omitempty"`
	WWN           string `json:"wwn,omitempty"`
	PlanDigest    string `json:"plan_digest,omitempty"`
	Ack           bool   `json:"ack,omitempty"`
}

// PartitionPlanView says what a partition change would do and why it may not be done.
type PartitionPlanView struct {
	Action        string   `json:"action"`
	Disk          string   `json:"disk"`
	Name          string   `json:"name"`
	DiskSizeBytes int64    `json:"disk_size_bytes"`
	Model         string   `json:"model"`
	Serial        string   `json:"serial"`
	WWN           string   `json:"wwn,omitempty"`
	Transport     string   `json:"transport,omitempty"`
	Table         string   `json:"table,omitempty"`
	Summary       string   `json:"summary"`
	Before        string   `json:"before"`
	After         string   `json:"after"`
	Steps         []string `json:"steps"`
	Warnings      []string `json:"warnings"`
	Refusals      []string `json:"refusals"`
	Ids           []string `json:"ids"`
	Digest        string   `json:"digest"`
	IdentityNote  string   `json:"identity_note,omitempty"`
	StartBytes    int64    `json:"start_bytes,omitempty"`
	SizeBytes     int64    `json:"size_bytes,omitempty"`
}

// PartitionResultView is what was done, and where the table as it was is kept.
type PartitionResultView struct {
	Disk       string   `json:"disk"`
	Action     string   `json:"action"`
	Summary    string   `json:"summary"`
	Steps      []string `json:"steps"`
	SavedTable string   `json:"saved_table"`
	Restored   bool     `json:"restored"`
}

func (r PartitionRequest) pb() *pb.PartitionRequest {
	return &pb.PartitionRequest{Action: r.Action, Disk: r.Disk, Number: r.Number, GapStartBytes: r.GapStartBytes, SizeBytes: r.SizeBytes,
		Label: r.Label, TypeId: r.TypeID, Serial: r.Serial, Wwn: r.WWN, PlanDigest: r.PlanDigest, Ack: r.Ack}
}

func partitionPlanView(p *pb.PartitionPlan) *PartitionPlanView {
	return &PartitionPlanView{Action: p.Action, Disk: p.Disk, Name: p.Name, DiskSizeBytes: p.DiskSizeBytes, Model: p.Model, Serial: p.Serial, WWN: p.Wwn,
		Transport: p.Transport, Table: p.Table, Summary: p.Summary, Before: p.Before, After: p.After, Steps: append([]string{}, p.Steps...),
		Warnings: append([]string{}, p.Warnings...), Refusals: append([]string{}, p.Refusals...), Ids: append([]string{}, p.Ids...),
		Digest: p.Digest, IdentityNote: p.IdentityNote, StartBytes: p.StartBytes, SizeBytes: p.SizeBytes}
}

// PlanPartition says what a partition change would do. Nothing is written.
func (s *NodeSystemService) PlanPartition(ctx context.Context, nodeID uint, req PartitionRequest) (*PartitionPlanView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	// Only what makes the plan goes to the node; the tick and the ids are for the apply.
	ask := req.pb()
	ask.Serial, ask.Wwn, ask.PlanDigest, ask.Ack = "", "", "", false
	p, err := s.agent.PlanPartition(ctx, node, ask)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return partitionPlanView(p), nil
}

// ApplyPartition makes one partition change after checking the tick, serial number and digest against a fresh plan.
// It is audited with what was planned, and the node saves the table as it was.
func (s *NodeSystemService) ApplyPartition(ctx context.Context, nodeID uint, req PartitionRequest, actor string) (*PartitionResultView, error) {
	plan, err := s.PlanPartition(ctx, nodeID, req)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) > 0 {
		return nil, fmt.Errorf("%w: this disk is not changed: %s", ErrConflict, strings.Join(plan.Refusals, "; "))
	}
	if !req.Ack {
		return nil, fmt.Errorf("%w: confirm the plan for this disk first", ErrInvalidInput)
	}
	if req.Serial != plan.Serial || req.WWN != plan.WWN {
		return nil, fmt.Errorf("%w: the disk's serial number or world-wide name is not the one you were shown, so it may be a different disk; read the plan again", ErrConflict)
	}
	if req.PlanDigest != plan.Digest {
		return nil, fmt.Errorf("%w: the disk or the node changed since you looked, read the plan again", ErrConflict)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	what := fmt.Sprintf("%s %s (%s), serial %q: %s (before: %s; after: %s)", plan.Disk, plan.Model, fmtBytes(plan.DiskSizeBytes), plan.Serial, plan.Summary, plan.Before, plan.After)
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "disk", Action: "partition-" + plan.Action, Target: plan.Disk, Detail: what, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	res, err := s.agent.ApplyPartition(ctx, node, req.pb())
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the partition table may have been changed: "+what
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error() + " (" + what + ")"
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return nil, err
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": what + "; the table as it was is saved at " + res.SavedTable}).Error
	return &PartitionResultView{Disk: res.Disk, Action: res.Action, Summary: res.Summary, Steps: append([]string{}, res.Steps...), SavedTable: res.SavedTable, Restored: res.Restored}, nil
}
