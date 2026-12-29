package services

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// restoreRefPattern is what the agent names a restore point; the controller checks it before sending anything.
var restoreRefPattern = regexp.MustCompile(`^rp-[0-9]+-[0-9]+$`)

const (
	maxVersionQuery  = 50  // package names asked about at once
	maxRestoreNames  = 200 // package names in a request to save or go back
	saveStateRunning = "running"
	saveStateDone    = "succeeded"
	saveStateFailed  = "failed"
)

// PackageVersionView is one package's installed and available versions.
type PackageVersionView struct {
	Name             string `json:"name"`
	InstalledVersion string `json:"installed_version"`
	CandidateVersion string `json:"candidate_version,omitempty"`
	OldSource        string `json:"old_source"` // saved, cache, repo or none: where the installed version could be had again
	KernelOrFirmware bool   `json:"kernel_or_firmware"`
	MigratesData     bool   `json:"migrates_data"`
	ProtectedReason  string `json:"protected_reason,omitempty"`
	Security         string `json:"security,omitempty"` // security, other or unknown: what kind of update is waiting
}

// RestartView says whether the node must restart for what was installed to take effect.
type RestartView struct {
	State         string   `json:"state"` // yes, no or unknown
	Reasons       []string `json:"reasons,omitempty"`
	UnknownReason string   `json:"unknown_reason,omitempty"`
}

// PackageVersionsView is what is installed, what an upgrade would bring, and whether going back is possible.
type PackageVersionsView struct {
	PackageManager    string               `json:"package_manager"`
	RestoreSupported  bool                 `json:"restore_supported"`
	UnsupportedReason string               `json:"unsupported_reason,omitempty"`
	Packages          []PackageVersionView `json:"packages"`
	Truncated         bool                 `json:"truncated"`
	Restart           *RestartView         `json:"restart,omitempty"`
}

// RestoreEntryView is one package in a restore point.
type RestoreEntryView struct {
	Name           string `json:"name"`
	OldVersion     string `json:"old_version"`
	NewVersion     string `json:"new_version,omitempty"`
	Saved          bool   `json:"saved"`
	Source         string `json:"source,omitempty"` // file or repo
	NotSavedReason string `json:"not_saved_reason,omitempty"`
	Bytes          int64  `json:"bytes,omitempty"`
}

// RestorePointView is a restore point kept on a node.
type RestorePointView struct {
	Ref               string             `json:"ref"`
	PackageManager    string             `json:"package_manager"`
	Supported         bool               `json:"supported"`
	UnsupportedReason string             `json:"unsupported_reason,omitempty"`
	Entries           []RestoreEntryView `json:"entries"`
	Bytes             int64              `json:"bytes"`
	CreatedAt         *time.Time         `json:"created_at,omitempty"`
	Pinned            bool               `json:"pinned"`              // held by a rollout: pruning keeps it
	PinnedBy          string             `json:"pinned_by,omitempty"` // who holds it, for example rollout:7
}

// RestoreSaveView is the state of the latest save started from here: saving can take minutes, so it runs on its own.
type RestoreSaveView struct {
	State      string            `json:"state"` // running, succeeded or failed
	Error      string            `json:"error,omitempty"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	Point      *RestorePointView `json:"point,omitempty"`
}

// RestorePointsView is the restore points on a node, newest first, and the latest save.
type RestorePointsView struct {
	PackageManager    string             `json:"package_manager"`
	Supported         bool               `json:"supported"`
	UnsupportedReason string             `json:"unsupported_reason,omitempty"`
	Points            []RestorePointView `json:"points"`
	Save              *RestoreSaveView   `json:"save,omitempty"`
}

// restoreSaves remembers the latest save per node. It is kept in memory only: the agent does the work and keeps the result.
type restoreSaves struct {
	mu   sync.Mutex
	last map[uint]*RestoreSaveView
}

func (r *restoreSaves) begin(node uint) (*RestoreSaveView, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil {
		r.last = map[uint]*RestoreSaveView{}
	}
	if cur := r.last[node]; cur != nil && cur.State == saveStateRunning {
		return nil, false
	}
	v := &RestoreSaveView{State: saveStateRunning, StartedAt: time.Now().UTC()}
	r.last[node] = v
	return v, true
}

func (r *restoreSaves) end(v *RestoreSaveView, point *RestorePointView, errText string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	v.FinishedAt, v.Point, v.Error = &now, point, errText
	v.State = saveStateDone
	if errText != "" {
		v.State = saveStateFailed
	}
}

func (r *restoreSaves) get(node uint) *RestoreSaveView {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v := r.last[node]; v != nil {
		c := *v
		return &c
	}
	return nil
}

func restorePointView(p *pb.RestorePoint) RestorePointView {
	v := RestorePointView{Ref: p.Ref, PackageManager: p.PackageManager, Supported: p.Supported, UnsupportedReason: p.UnsupportedReason,
		Entries: []RestoreEntryView{}, Bytes: p.Bytes, Pinned: p.Pinned, PinnedBy: p.PinnedBy}
	if p.CreatedAt != nil {
		t := p.CreatedAt.AsTime()
		v.CreatedAt = &t
	}
	for _, e := range p.Entries {
		v.Entries = append(v.Entries, RestoreEntryView{Name: e.Name, OldVersion: e.OldVersion, NewVersion: e.NewVersion, Saved: e.Saved,
			Source: e.Source, NotSavedReason: e.NotSavedReason, Bytes: e.Bytes})
	}
	return v
}

func checkNames(names []string, max int, allowEmpty bool) error {
	if len(names) == 0 && !allowEmpty {
		return fmt.Errorf("%w: give at least one package name", ErrInvalidInput)
	}
	if len(names) > max {
		return fmt.Errorf("%w: give at most %d package names", ErrInvalidInput, max)
	}
	for _, n := range names {
		if !packageName.MatchString(n) {
			return fmt.Errorf("%w: %q is not a valid package name", ErrInvalidInput, n)
		}
	}
	return nil
}

func checkRestoreRequest(ref string, names []string) error {
	if !restoreRefPattern.MatchString(ref) {
		return fmt.Errorf("%w: give the restore point to go back to", ErrInvalidInput)
	}
	return checkNames(names, maxRestoreNames, false)
}

// PackageVersions says what is installed, what an upgrade would bring and whether the installed version could be put back.
func (s *NodeSystemService) PackageVersions(ctx context.Context, nodeID uint, names []string) (*PackageVersionsView, error) {
	if err := checkNames(names, maxVersionQuery, true); err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	r, err := s.agent.PackageVersions(ctx, node, names)
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &PackageVersionsView{PackageManager: r.PackageManager, RestoreSupported: r.RestoreSupported, UnsupportedReason: r.UnsupportedReason, Packages: []PackageVersionView{}, Truncated: r.Truncated}
	for _, p := range r.Packages {
		v.Packages = append(v.Packages, PackageVersionView{Name: p.Name, InstalledVersion: p.InstalledVersion, CandidateVersion: p.CandidateVersion,
			OldSource: p.OldSource, KernelOrFirmware: p.KernelOrFirmware, MigratesData: p.MigratesData, ProtectedReason: p.ProtectedReason,
			Security: p.Security})
	}
	if r.Restart != nil {
		v.Restart = &RestartView{State: r.Restart.State, Reasons: r.Restart.Reasons, UnknownReason: r.Restart.UnknownReason}
	}
	return v, nil
}

// RestorePoints lists the restore points kept on a node, with the state of the latest save started from here.
func (s *NodeSystemService) RestorePoints(ctx context.Context, nodeID uint) (*RestorePointsView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	r, err := s.agent.ListRestorePoints(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &RestorePointsView{PackageManager: r.PackageManager, Supported: r.Supported, UnsupportedReason: r.UnsupportedReason, Points: []RestorePointView{}, Save: s.saves.get(node.ID)}
	for _, p := range r.Points {
		v.Points = append(v.Points, restorePointView(p))
	}
	return v, nil
}

// SaveRestorePoint starts saving a restore point of the named packages (none named: every upgradable one). It can take
// minutes, so it runs on its own and RestorePoints shows how it went. One save per node at a time.
func (s *NodeSystemService) SaveRestorePoint(ctx context.Context, nodeID uint, names []string, actor string) error {
	if err := checkNames(names, maxRestoreNames, true); err != nil {
		return err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return err
	}
	state, ok := s.saves.begin(node.ID)
	if !ok {
		return fmt.Errorf("%w: a restore point is already being saved on this node", ErrConflict)
	}
	target := strings.Join(names, " ")
	if target == "" {
		target = "every upgradable package"
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "packages", Action: "save_restore_point", Target: target, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		s.saves.end(state, nil, "the action could not be recorded")
		return fmt.Errorf("record the action: %w", err)
	}
	bg := context.WithoutCancel(ctx)
	go func() {
		p, err := s.agent.SaveRestorePoint(bg, node, names)
		switch {
		case err != nil:
			err = systemAgentError(err)
			s.saves.end(state, nil, err.Error())
			_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionFailed, "detail": err.Error()}).Error
		case !p.Supported:
			s.saves.end(state, nil, p.UnsupportedReason)
			_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionFailed, "detail": p.UnsupportedReason}).Error
		default:
			pv := restorePointView(p)
			s.saves.end(state, &pv, "")
			_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": "restore point " + p.Ref}).Error
		}
	}()
	return nil
}

// PreviewRestore shows what going back to a restore point would do, from the package manager's own dry run.
func (s *NodeSystemService) PreviewRestore(ctx context.Context, nodeID uint, ref string, names []string) (*PackagePreviewView, error) {
	if err := checkRestoreRequest(ref, names); err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PreviewPackageRestore(ctx, node, ref, names)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return packagePreviewView(p), nil
}

// StartRestore puts the named packages back to the versions in a restore point, and records it in the audit trail.
// Its job is followed like any package job.
func (s *NodeSystemService) StartRestore(ctx context.Context, nodeID uint, ref string, names []string, actor string) (string, error) {
	if err := checkRestoreRequest(ref, names); err != nil {
		return "", err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return "", err
	}
	return s.startAuditedJob(ctx, node, actor, "downgrade", ref+" "+strings.Join(names, " "), func() (string, error) {
		return s.agent.StartPackageRestore(ctx, node, ref, names)
	})
}

// RolloutStates says whether a rollout is still running or paused. known is false when the rollout is not on record.
type RolloutStates interface {
	RolloutActive(ctx context.Context, rolloutID string) (active bool, known bool)
}

// SetRolloutStates tells the service where to ask whether a rollout that holds a restore point is still active.
func (s *NodeSystemService) SetRolloutStates(r RolloutStates) { s.rollouts = r }

// ConfirmRequiredError is returned when a restore point is held by a rollout that may still need it, or when nothing
// can say. The request is sent again with the person's confirmation to go ahead.
type ConfirmRequiredError struct{ Message string }

func (e *ConfirmRequiredError) Error() string { return e.Message }
func (e *ConfirmRequiredError) Unwrap() error { return ErrConflict }

// IsConfirmRequired reports whether err asks for a confirmation.
func IsConfirmRequired(err error) bool {
	var c *ConfirmRequiredError
	return errors.As(err, &c)
}

// holdNeedsConfirm says why a held restore point must not be unpinned or deleted without the person's say, or "".
func (s *NodeSystemService) holdNeedsConfirm(ctx context.Context, p *pb.RestorePoint) string {
	if !p.Pinned {
		return ""
	}
	id, isRollout := strings.CutPrefix(p.PinnedBy, "rollout:")
	switch {
	case !isRollout || id == "":
		return fmt.Sprintf("%s is held by %q, which this page cannot check", p.Ref, p.PinnedBy)
	case s.rollouts == nil:
		return fmt.Sprintf("%s is held by rollout %s, and whether that rollout is still running could not be checked", p.Ref, id)
	}
	active, known := s.rollouts.RolloutActive(ctx, id)
	switch {
	case !known:
		// No record, or one that could not be read: it may still be needed, so the person decides.
		return fmt.Sprintf("%s is held by rollout %s, and whether that rollout is still running could not be checked", p.Ref, id)
	case active:
		return fmt.Sprintf("%s is held by rollout %s, which is still running or paused and may need it to go back", p.Ref, id)
	}
	return ""
}

// changeRestorePoint unpins or deletes a restore point and records it. A held one is changed only when no active
// rollout holds it, or the person confirmed.
func (s *NodeSystemService) changeRestorePoint(ctx context.Context, nodeID uint, ref string, confirm bool, actor, action string) error {
	if !restoreRefPattern.MatchString(ref) {
		return fmt.Errorf("%w: give the restore point", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return err
	}
	list, err := s.agent.ListRestorePoints(ctx, node)
	if err != nil {
		return systemAgentError(err)
	}
	var point *pb.RestorePoint
	for _, p := range list.Points {
		if p.Ref == ref {
			point = p
		}
	}
	if point == nil {
		return fmt.Errorf("%w: the restore point %s is not on this node", ErrNotFound, ref)
	}
	detail := ""
	if why := s.holdNeedsConfirm(ctx, point); why != "" {
		if !confirm {
			return &ConfirmRequiredError{Message: why + "; confirm to go ahead anyway"}
		}
		detail = "confirmed over: " + why
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "packages", Action: action, Target: ref + " " + point.PinnedBy, Result: models.NodeActionStarted, Detail: detail}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return fmt.Errorf("record the action: %w", err)
	}
	if action == "delete_restore_point" {
		_, err = s.agent.DeleteRestorePoint(ctx, node, ref)
	} else {
		_, err = s.agent.UnpinRestorePoint(ctx, node, ref)
	}
	if err != nil {
		err = systemAgentError(err)
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionFailed, "detail": strings.TrimSpace(detail + " " + err.Error())}).Error
		return err
	}
	_ = s.db.DB().Model(rec).Update("result", models.NodeActionOK).Error
	return nil
}

// UnpinRestorePoint lets a restore point be pruned again.
func (s *NodeSystemService) UnpinRestorePoint(ctx context.Context, nodeID uint, ref string, confirm bool, actor string) error {
	return s.changeRestorePoint(ctx, nodeID, ref, confirm, actor, "unpin_restore_point")
}

// DeleteRestorePoint deletes a restore point and its saved files.
func (s *NodeSystemService) DeleteRestorePoint(ctx context.Context, nodeID uint, ref string, confirm bool, actor string) error {
	return s.changeRestorePoint(ctx, nodeID, ref, confirm, actor, "delete_restore_point")
}
