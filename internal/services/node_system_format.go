package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// FormatRequest asks to erase one whole disk of a node. The plan is made from the device, the filesystem and the
// label; the name, serial number and digest must come from a plan the person has read.
type FormatRequest struct {
	Device      string `json:"device"`
	Fstype      string `json:"fstype"`
	Label       string `json:"label,omitempty"`
	ConfirmName string `json:"confirm_name,omitempty"`
	Serial      string `json:"serial,omitempty"`
	WWN         string `json:"wwn,omitempty"`
	PlanDigest  string `json:"plan_digest,omitempty"`
}

// FormatPlanView is what is on a disk, what formatting it would destroy, and why it may not be done.
type FormatPlanView struct {
	Device           string   `json:"device"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	SizeBytes        int64    `json:"size_bytes"`
	Model            string   `json:"model"`
	Serial           string   `json:"serial"`
	WWN              string   `json:"wwn,omitempty"`
	Transport        string   `json:"transport,omitempty"`
	Removable        bool     `json:"removable"`
	Contents         []string `json:"contents"`
	Ids              []string `json:"ids"`
	Refusals         []string `json:"refusals"`
	Fstype           string   `json:"fstype"`
	Label            string   `json:"label"`
	AvailableFstypes []string `json:"available_fstypes"`
	IdentityNote     string   `json:"identity_note,omitempty"`
	Digest           string   `json:"digest"`
}

// FormatResultView is how the disk looks after the erase.
type FormatResultView struct {
	Device string   `json:"device"`
	Fstype string   `json:"fstype"`
	Label  string   `json:"label"`
	UUID   string   `json:"uuid"`
	Steps  []string `json:"steps"`
}

func (r FormatRequest) pb() *pb.FormatRequest {
	return &pb.FormatRequest{Device: r.Device, Fstype: r.Fstype, Label: r.Label, ConfirmName: r.ConfirmName, Serial: r.Serial, Wwn: r.WWN, PlanDigest: r.PlanDigest}
}

func formatPlanView(p *pb.FormatPlan) *FormatPlanView {
	v := &FormatPlanView{Device: p.Device, Name: p.Name, Type: p.Type, SizeBytes: p.SizeBytes, Model: p.Model, Serial: p.Serial, WWN: p.Wwn,
		Transport: p.Transport, Removable: p.Removable, Contents: append([]string{}, p.Contents...), Ids: append([]string{}, p.Ids...), Refusals: append([]string{}, p.Refusals...),
		Fstype: p.Fstype, Label: p.Label, AvailableFstypes: append([]string{}, p.AvailableFstypes...), IdentityNote: p.IdentityNote, Digest: p.Digest}
	return v
}

// PlanFormat reads a disk and says what formatting it would destroy. Nothing is written.
func (s *NodeSystemService) PlanFormat(ctx context.Context, nodeID uint, req FormatRequest) (*FormatPlanView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PlanFormat(ctx, node, &pb.FormatRequest{Device: req.Device, Fstype: req.Fstype, Label: req.Label})
	if err != nil {
		return nil, systemAgentError(err)
	}
	return formatPlanView(p), nil
}

// ApplyFormat erases a disk and makes a new filesystem on it. What is on the disk, and its serial number, are
// written to the audit record before anything is written to the disk, so even an attempt that never finishes
// shows what it was about to destroy.
func (s *NodeSystemService) ApplyFormat(ctx context.Context, nodeID uint, req FormatRequest, actor string) (*FormatResultView, error) {
	plan, err := s.PlanFormat(ctx, nodeID, req)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) > 0 {
		return nil, fmt.Errorf("%w: this disk is not formatted: %s", ErrConflict, strings.Join(plan.Refusals, "; "))
	}
	if req.ConfirmName != plan.Name {
		return nil, fmt.Errorf("%w: type the disk's name (%s) to confirm", ErrInvalidInput, plan.Name)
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
	what := fmt.Sprintf("%s %s (%s), serial %q; destroys: %s; new filesystem %s", plan.Device, plan.Model, fmtBytes(plan.SizeBytes), plan.Serial, strings.Join(plan.Contents, "; "), plan.Fstype)
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "disk", Action: "format", Target: plan.Device, Detail: what, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	res, err := s.agent.ApplyFormat(ctx, node, req.pb())
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the disk may be erased or half erased: "+what
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error() + " (" + what + ")"
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return nil, err
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": what + "; now " + res.Fstype + " " + res.Uuid}).Error
	return &FormatResultView{Device: res.Device, Fstype: res.Fstype, Label: res.Label, UUID: res.Uuid, Steps: append([]string{}, res.Steps...)}, nil
}

func fmtBytes(b int64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}
