package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// powerProbePorts are the TCP ports tried to see whether a node whose agent stopped answering is still up: ssh,
// and the agent's usual port (the agent may be the very thing that stopped).
var powerProbePorts = []int{22, 9091}

// nodeAnswers says whether anything on the host still answers on the network. A refused connection counts: it
// comes from the node's own network stack. Silence for the whole timeout does not. It is a variable for tests.
var nodeAnswers = func(host string) bool {
	for _, port := range powerProbePorts {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
		if err == nil {
			_ = c.Close()
			return true
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return true
		}
	}
	return false
}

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
	// PlanDigest is the digest of the plan the person read. An acknowledgement covers that plan only.
	PlanDigest string `json:"plan_digest,omitempty"`
	// Trial makes the reboot a one-time boot with the staged kernel command line (reboot only).
	Trial bool `json:"trial,omitempty"`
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
	Trial           bool     `json:"trial,omitempty"`
	Digest          string   `json:"digest"`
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
	return s.PlanPowerFor(ctx, nodeID, action, false)
}

// PlanPowerFor is PlanPower, and for a trial the reboot that boots once with a staged kernel command line.
func (s *NodeSystemService) PlanPowerFor(ctx context.Context, nodeID uint, action string, trial bool) (*PowerPlanView, error) {
	if trial && action != "reboot" {
		return nil, fmt.Errorf("%w: a trial boot is a reboot", ErrInvalidInput)
	}
	if action != "reboot" && action != "shutdown" {
		return nil, fmt.Errorf("%w: the action must be reboot or shutdown", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PlanPower(ctx, node, &pb.PowerRequest{Action: action, Trial: trial})
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &PowerPlanView{Trial: p.Trial, Action: p.Action, Hostname: p.Hostname, Refused: p.Refused, Warnings: append([]string{}, p.Warnings...),
		ComesBack: p.ComesBack, ComesBackDetail: p.ComesBackDetail, NeedsHostname: p.NeedsHostname}
	cluster := s.clusterPowerWarnings(node)
	v.Warnings = append(v.Warnings, cluster...)
	// The node's own digest and a digest of what the controller added: the agent checks its part again at the
	// moment of the action, and the controller checks the rest.
	ch := sha256.Sum256([]byte(strings.Join(cluster, "\n")))
	v.Digest = p.Digest + ":" + hex.EncodeToString(ch[:])
	if st := powerTrack.get(nodeID); st != nil && st.State == "waiting" && v.Refused == "" {
		v.Refused = "a " + st.Action + " of this node is already under way"
	}
	return v, nil
}

// ApplyPower reboots or shuts a node down. It is audited, and the controller then watches for the node to go away
// and come back, so the person can see whether it did.
func (s *NodeSystemService) ApplyPower(ctx context.Context, nodeID uint, req PowerRequest, actor string) (*PowerStateView, error) {
	plan, err := s.PlanPowerFor(ctx, nodeID, req.Action, req.Trial)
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
	agentDigest, clusterDigest, _ := strings.Cut(req.PlanDigest, ":")
	if req.PlanDigest != "" || len(plan.Warnings) > 0 {
		if _, fresh, _ := strings.Cut(plan.Digest, ":"); clusterDigest != fresh || agentDigest == "" {
			return nil, fmt.Errorf("%w: things changed since you looked, read the plan again", ErrConflict)
		}
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "power", Action: req.Action, Target: node.Name, Result: models.NodeActionStarted}
	if req.Trial {
		rec.Detail = "one-time boot with the staged kernel command line"
	}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	st, err := s.agent.ApplyPower(ctx, node, &pb.PowerRequest{Action: req.Action, ConfirmHostname: req.ConfirmHostname, Acknowledge: req.Acknowledge, PlanDigest: agentDigest, Trial: req.Trial})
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
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": rec.Detail + "; scheduled; waiting to see the node " + map[string]string{"reboot": "come back", "shutdown": "go down"}[req.Action]}).Error
	limit := powerRebootWait
	if req.Action == "shutdown" {
		limit = powerShutdownWait
	}
	go s.watchPower(node, rec, st.GetBootId(), req.Action, started, limit, powerPollEvery, nodeAnswers)
	out := *view
	return &out, nil
}

// watchPower follows the node until it has restarted or gone down, or the time is up.
func (s *NodeSystemService) watchPower(node *models.Node, rec *models.NodeAction, oldBoot, action string, started time.Time, limit, pollEvery time.Duration, answers func(string) bool) {
	finish := func(state, detail string) {
		secs := int(time.Since(started).Seconds())
		powerTrack.set(node.ID, &PowerStateView{Action: action, State: state, StartedAt: started, Seconds: secs, Detail: detail})
		result := models.NodeActionOK
		if state == "not_back" || state == "still_running" {
			result = models.NodeActionUnknown
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	unconfirmed := false
	for time.Since(started) < limit {
		time.Sleep(pollEvery)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		p, err := s.agent.PlanPower(ctx, node, &pb.PowerRequest{Action: "reboot"})
		cancel()
		switch {
		case action == "reboot" && err == nil && p.GetBootId() != "" && p.GetBootId() != oldBoot:
			finish("back", fmt.Sprintf("the node restarted and answered again after %d seconds", int(time.Since(started).Seconds())))
			return
		case action == "shutdown" && err != nil:
			// The agent closes its own server first when it is asked to stop and then waits for installers, so
			// its silence alone does not mean the node is off. Off needs the rest of the node to be silent too.
			if !answers(node.IPAddress) {
				finish("off", fmt.Sprintf("the node stopped answering after %d seconds", int(time.Since(started).Seconds())))
				return
			}
			unconfirmed = true
			powerTrack.set(node.ID, &PowerStateView{Action: action, State: "waiting", StartedAt: started, Seconds: int(time.Since(started).Seconds()),
				Detail: "the agent stopped answering, but the node still answers on the network; it may still be finishing something"})
		case action == "shutdown":
			unconfirmed = false
		}
	}
	if action == "shutdown" && unconfirmed {
		finish("still_running", "the agent stopped answering, but the node still answers on the network; it may still be finishing something, so it is not shown as off")
		return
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

// SetPowerProbeForTest replaces the network check and shortens the wait for a shutdown; it returns what puts
// them back.
func SetPowerProbeForTest(answers func(host string) bool, shutdownWait time.Duration) func() {
	oldA, oldW := nodeAnswers, powerShutdownWait
	nodeAnswers, powerShutdownWait = answers, shutdownWait
	return func() { nodeAnswers, powerShutdownWait = oldA, oldW }
}

// ResetPowerForTest forgets every restart the controller was following.
func ResetPowerForTest() {
	powerTrack.mu.Lock()
	powerTrack.by = nil
	powerTrack.mu.Unlock()
}
