package services

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// Timings for waiting on a restart; variables for tests.
var (
	powerPollEvery    = 5 * time.Second
	powerRebootWait   = 10 * time.Minute
	powerShutdownWait = 5 * time.Minute
)

// PowerRequest is a reboot or shutdown the person asked for.
type PowerRequest struct {
	Action          string `json:"action"`
	ConfirmHostname string `json:"confirm_hostname,omitempty"`
	Acknowledge     bool   `json:"acknowledge,omitempty"`
}

// PowerPlanView is what a restart would interrupt, from the node and from what the controller knows of its cluster.
type PowerPlanView struct {
	Action          string   `json:"action"`
	Hostname        string   `json:"hostname"`
	Refused         string   `json:"refused,omitempty"`
	Warnings        []string `json:"warnings"`
	ComesBack       string   `json:"comes_back"`
	ComesBackDetail string   `json:"comes_back_detail"`
	NeedsHostname   bool     `json:"needs_hostname"`
}

// PowerStateView follows a restart until the node is back (or gone).
type PowerStateView struct {
	Action    string    `json:"action"`
	State     string    `json:"state"` // waiting, back, off, not_back, still_running
	StartedAt time.Time `json:"started_at"`
	Seconds   int       `json:"seconds"`
	Detail    string    `json:"detail"`
}

type powerTracker struct {
	mu sync.Mutex
	by map[uint]*PowerStateView
}

func (t *powerTracker) get(id uint) *PowerStateView {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v := t.by[id]; v != nil {
		c := *v
		return &c
	}
	return nil
}

func (t *powerTracker) set(id uint, v *PowerStateView) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.by == nil {
		t.by = map[uint]*PowerStateView{}
	}
	t.by[id] = v
}

var powerTrack powerTracker

// clusterPowerWarnings says what taking this node down means for its cluster.
func (s *NodeSystemService) clusterPowerWarnings(node *models.Node) []string {
	if node.ClusterID == nil || node.Role != models.NodeRoleMaster {
		return nil
	}
	var cl models.Cluster
	if err := s.db.DB().First(&cl, *node.ClusterID).Error; err != nil {
		return nil
	}
	var servers int64
	s.db.DB().Model(&models.Node{}).Where("cluster_id = ? AND role = ?", cl.ID, models.NodeRoleMaster).Count(&servers)
	switch {
	case servers <= 1:
		return []string{fmt.Sprintf("This node is the only server of the cluster %q: the cluster's API and scheduling stop until it is back.", cl.Name)}
	case servers-1 < servers/2+1:
		return []string{fmt.Sprintf("This node is one of %d servers of the cluster %q. Without it the rest are not a majority, so the cluster stops until it is back.", servers, cl.Name)}
	}
	return []string{fmt.Sprintf("This node is one of %d servers of the cluster %q; the cluster keeps running while the others stay up.", servers, cl.Name)}
}

// PlanPower says what a reboot or shutdown would interrupt.
func (s *NodeSystemService) PlanPower(ctx context.Context, nodeID uint, action string) (*PowerPlanView, error) {
	if action != "reboot" && action != "shutdown" {
		return nil, fmt.Errorf("%w: the action must be reboot or shutdown", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PlanPower(ctx, node, &pb.PowerRequest{Action: action})
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &PowerPlanView{Action: p.Action, Hostname: p.Hostname, Refused: p.Refused, Warnings: append([]string{}, p.Warnings...),
		ComesBack: p.ComesBack, ComesBackDetail: p.ComesBackDetail, NeedsHostname: p.NeedsHostname}
	v.Warnings = append(v.Warnings, s.clusterPowerWarnings(node)...)
	if st := powerTrack.get(nodeID); st != nil && st.State == "waiting" && v.Refused == "" {
		v.Refused = "a " + st.Action + " of this node is already under way"
	}
	return v, nil
}

// ApplyPower reboots or shuts a node down. It is audited, and the controller then watches for the node to go away
// and come back, so the person can see whether it did.
func (s *NodeSystemService) ApplyPower(ctx context.Context, nodeID uint, req PowerRequest, actor string) (*PowerStateView, error) {
	plan, err := s.PlanPower(ctx, nodeID, req.Action)
	if err != nil {
		return nil, err
	}
	if plan.Refused != "" {
		return nil, fmt.Errorf("%w: %s", ErrConflict, plan.Refused)
	}
	if plan.NeedsHostname && req.ConfirmHostname != plan.Hostname {
		return nil, fmt.Errorf("%w: type the node's name (%s) to confirm a shutdown", ErrInvalidInput, plan.Hostname)
	}
	if len(plan.Warnings) > 0 && !req.Acknowledge {
		return nil, fmt.Errorf("%w: this node runs things a restart interrupts; say that you have read the warnings to go on", ErrConflict)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "power", Action: req.Action, Target: node.Name, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	st, err := s.agent.ApplyPower(ctx, node, &pb.PowerRequest{Action: req.Action, ConfirmHostname: req.ConfirmHostname, Acknowledge: req.Acknowledge})
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the restart may have been scheduled"
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error()
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return nil, err
	}
	started := time.Now()
	view := &PowerStateView{Action: req.Action, State: "waiting", StartedAt: started, Detail: "the node was told to " + map[string]string{"reboot": "restart", "shutdown": "shut down"}[req.Action]}
	powerTrack.set(nodeID, view)
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": "scheduled; waiting to see the node " + map[string]string{"reboot": "come back", "shutdown": "go down"}[req.Action]}).Error
	go s.watchPower(node, rec, st.GetBootId(), req.Action, started)
	out := *view
	return &out, nil
}

// watchPower follows the node until it has restarted or gone down, or the time is up.
func (s *NodeSystemService) watchPower(node *models.Node, rec *models.NodeAction, oldBoot, action string, started time.Time) {
	limit := powerRebootWait
	if action == "shutdown" {
		limit = powerShutdownWait
	}
	finish := func(state, detail string) {
		secs := int(time.Since(started).Seconds())
		powerTrack.set(node.ID, &PowerStateView{Action: action, State: state, StartedAt: started, Seconds: secs, Detail: detail})
		result := models.NodeActionOK
		if state == "not_back" || state == "still_running" {
			result = models.NodeActionUnknown
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	for time.Since(started) < limit {
		time.Sleep(powerPollEvery)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		p, err := s.agent.PlanPower(ctx, node, &pb.PowerRequest{Action: "reboot"})
		cancel()
		switch {
		case action == "reboot" && err == nil && p.GetBootId() != "" && p.GetBootId() != oldBoot:
			finish("back", fmt.Sprintf("the node restarted and answered again after %d seconds", int(time.Since(started).Seconds())))
			return
		case action == "shutdown" && err != nil:
			finish("off", fmt.Sprintf("the node stopped answering after %d seconds", int(time.Since(started).Seconds())))
			return
		}
	}
	if action == "reboot" {
		finish("not_back", fmt.Sprintf("the node did not come back within %d minutes; it may still be starting, or it may need someone at it", int(limit.Minutes())))
		return
	}
	finish("still_running", "the node still answered after the shutdown was asked for")
}

// PowerState is the latest restart the controller is following for a node, or nil.
func (s *NodeSystemService) PowerState(nodeID uint) *PowerStateView {
	v := powerTrack.get(nodeID)
	if v != nil && v.State == "waiting" {
		v.Seconds = int(time.Since(v.StartedAt).Seconds())
	}
	return v
}

// SetPowerPollForTest speeds up the wait for a restart; it returns what puts the old value back.
func SetPowerPollForTest(d time.Duration) func() {
	old := powerPollEvery
	powerPollEvery = d
	return func() { powerPollEvery = old }
}
