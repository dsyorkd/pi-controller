package services

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// SystemChangeRequest is one typed change to a node's name, time or DNS.
type SystemChangeRequest struct {
	Kind         string   `json:"kind"` // hostname, timezone, ntp, dns or network
	Hostname     string   `json:"hostname,omitempty"`
	Timezone     string   `json:"timezone,omitempty"`
	NTPServers   []string `json:"ntp_servers,omitempty"`
	DNSServers   []string `json:"dns_servers,omitempty"`
	DNSSearch    []string `json:"dns_search,omitempty"`
	AllowNetboot bool     `json:"allow_netboot,omitempty"`
	// network (and, optionally, dns on a node whose DNS belongs to a connection)
	Interface   string `json:"interface,omitempty"`
	IPv4Method  string `json:"ipv4_method,omitempty"` // dhcp or static
	IPv4Address string `json:"ipv4_address,omitempty"`
	IPv4Gateway string `json:"ipv4_gateway,omitempty"`
	AllowPath   bool   `json:"allow_path,omitempty"` // the person accepted that the node could lose its connection
}

// SystemChangePlanView is what a change would do, from the node's own check.
type SystemChangePlanView struct {
	Summary  string   `json:"summary"`
	Before   string   `json:"before"`
	After    string   `json:"after"`
	Steps    []string `json:"steps"`
	Warnings []string `json:"warnings"`
	Refused  string   `json:"refused,omitempty"`
}

// SystemChangeView is a change's state on the node.
type SystemChangeView struct {
	ChangeID         string     `json:"change_id"`
	Kind             string     `json:"kind"`
	Summary          string     `json:"summary"`
	State            string     `json:"state"` // applying, pending_confirm, reverting, confirmed, reverted or failed
	Detail           string     `json:"detail,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	Deadline         *time.Time `json:"deadline,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	CanRetryRollback bool       `json:"can_retry_rollback,omitempty"` // the roll back did not finish and can be tried again
}

const (
	maxChangeList  = 10
	maxChangeValue = 253
	changeConfirm  = 120 // seconds the node waits for a confirmation before rolling back
)

var changeKinds = map[string]bool{"hostname": true, "timezone": true, "ntp": true, "dns": true, "network": true}

// toPB checks a request's shape (the node checks its meaning) so the audit
// trail and the agent only ever see short, plain values.
func (r SystemChangeRequest) toPB() (*pb.SystemChange, error) {
	if !changeKinds[r.Kind] {
		return nil, fmt.Errorf("%w: unknown change %q", ErrInvalidInput, r.Kind)
	}
	for _, list := range [][]string{r.NTPServers, r.DNSServers, r.DNSSearch, {r.Hostname, r.Timezone, r.Interface, r.IPv4Method, r.IPv4Address, r.IPv4Gateway}} {
		if len(list) > maxChangeList {
			return nil, fmt.Errorf("%w: too many values", ErrInvalidInput)
		}
		for _, v := range list {
			if len(v) > maxChangeValue || strings.ContainsAny(v, "\r\n\x00") {
				return nil, fmt.Errorf("%w: a value is too long or has a line break", ErrInvalidInput)
			}
		}
	}
	return &pb.SystemChange{Kind: r.Kind, Hostname: r.Hostname, Timezone: r.Timezone, NtpServers: r.NTPServers,
		DnsServers: r.DNSServers, DnsSearch: r.DNSSearch, AllowNetboot: r.AllowNetboot,
		Interface: r.Interface, Ipv4Method: r.IPv4Method, Ipv4Address: r.IPv4Address, Ipv4Gateway: r.IPv4Gateway, AllowPath: r.AllowPath}, nil
}

// target is a short description for the audit trail.
func (r SystemChangeRequest) target() string {
	switch r.Kind {
	case "hostname":
		return r.Hostname
	case "timezone":
		return r.Timezone
	case "ntp":
		return strings.Join(r.NTPServers, " ")
	case "network":
		t := r.Interface + " " + r.IPv4Method
		if r.IPv4Address != "" {
			t += " " + r.IPv4Address
		}
		return t
	}
	return strings.Join(r.DNSServers, " ")
}

func changeView(st *pb.SystemChangeStatus) *SystemChangeView {
	v := &SystemChangeView{ChangeID: st.ChangeId, Kind: st.Kind, Summary: st.Summary, State: st.State, Detail: st.Detail, StartedAt: st.StartedAt.AsTime(), CanRetryRollback: st.CanRetryRollback}
	if st.Deadline != nil {
		t := st.Deadline.AsTime()
		v.Deadline = &t
	}
	if st.FinishedAt != nil {
		t := st.FinishedAt.AsTime()
		v.FinishedAt = &t
	}
	return v
}

// PlanSystemChange shows what a change would do on a node, without doing it.
func (s *NodeSystemService) PlanSystemChange(ctx context.Context, nodeID uint, req SystemChangeRequest) (*SystemChangePlanView, error) {
	ch, err := req.toPB()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PlanSystemChange(ctx, node, ch)
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &SystemChangePlanView{Summary: p.Summary, Before: p.Before, After: p.After, Steps: p.Steps, Warnings: p.Warnings, Refused: p.Refused}
	if v.Steps == nil {
		v.Steps = []string{}
	}
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	return v, nil
}

// ApplySystemChange applies a change and confirms it once the node has been
// read again with the new settings in effect. If that cannot be done the node
// rolls the change back by itself at its deadline. Every attempt is audited,
// record first.
func (s *NodeSystemService) ApplySystemChange(ctx context.Context, nodeID uint, req SystemChangeRequest, actor string) (*SystemChangeView, error) {
	ch, err := req.toPB()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "system", Action: req.Kind, Target: req.target(), Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	settle := func(result, detail string) {
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	st, err := s.agent.ApplySystemChange(ctx, node, ch, changeConfirm)
	if err != nil {
		if timedOut(err) {
			settle(models.NodeActionUnknown, "no answer in time; the change may have been applied and will roll back by itself unless it is confirmed")
		} else {
			settle(models.NodeActionFailed, systemAgentError(err).Error())
		}
		return nil, systemAgentError(err)
	}
	// The node answers over the same connection: read it again with the new settings, then keep the change.
	if err := s.verifyChange(ctx, node, req); err != nil {
		settle(models.NodeActionFailed, "applied but not confirmed, so it will be rolled back: "+err.Error())
		return changeView(st), fmt.Errorf("%w: the change was applied but could not be checked afterwards (%v), so the node will roll it back at %s",
			ErrConflict, err, st.Deadline.AsTime().UTC().Format("15:04:05 UTC"))
	}
	done, err := s.agent.ConfirmSystemChange(ctx, node, st.ChangeId)
	if err != nil {
		settle(models.NodeActionUnknown, "applied and checked, but confirming it failed; the node may roll it back: "+err.Error())
		return changeView(st), systemAgentError(err)
	}
	settle(models.NodeActionOK, "change "+done.ChangeId)
	return changeView(done), nil
}

// verifyChange reads the node's inventory and checks what can be checked.
func (s *NodeSystemService) verifyChange(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	inv, err := s.agent.SystemInventory(ctx, node)
	if err != nil {
		return fmt.Errorf("the node did not answer: %w", err)
	}
	switch req.Kind {
	case "hostname":
		if !strings.EqualFold(inv.Hostname, strings.TrimSpace(req.Hostname)) {
			return fmt.Errorf("the node still reports the name %q", inv.Hostname)
		}
	case "timezone":
		if inv.GetTime().GetTimezone() != strings.TrimSpace(req.Timezone) {
			return fmt.Errorf("the node reports the time zone %q", inv.GetTime().GetTimezone())
		}
	case "ntp":
		if inv.GetTime().GetService() == "systemd-timesyncd" && strings.Join(inv.GetTime().GetServers(), " ") != strings.Join(trimAll(req.NTPServers), " ") {
			return fmt.Errorf("the node reports other time servers")
		}
	case "dns":
		// systemd-resolved lists its local stub here, so only a plain resolv.conf can be compared.
		if inv.GetDns().GetResolver() == "static" {
			have := map[string]bool{}
			for _, d := range inv.GetDns().GetServers() {
				have[d] = true
			}
			for _, d := range trimAll(req.DNSServers) {
				if !have[d] {
					return fmt.Errorf("the node does not list the DNS server %s", d)
				}
			}
		}
	}
	return nil
}

func trimAll(in []string) []string {
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// LatestSystemChange reports the most recent change on a node.
func (s *NodeSystemService) LatestSystemChange(ctx context.Context, nodeID uint) (*SystemChangeView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	st, err := s.agent.SystemChange(ctx, node, "")
	if err != nil {
		return nil, systemAgentError(err)
	}
	return changeView(st), nil
}

var changeIDPattern = regexp.MustCompile(`^[0-9]{1,12}-[0-9a-f]{12}$`)

// RetryRollback asks the node to run the roll back of a change again, after the
// cause of the first failure (a service that was down, a link that was cut) has
// been put right. The attempt is audited.
func (s *NodeSystemService) RetryRollback(ctx context.Context, nodeID uint, changeID, actor string) (*SystemChangeView, error) {
	if !changeIDPattern.MatchString(changeID) {
		return nil, fmt.Errorf("%w: that is not a change id", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "system", Action: "retry_rollback", Target: changeID, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	settle := func(result, detail string) {
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	st, err := s.agent.RetrySystemChangeRollback(ctx, node, changeID)
	if err != nil {
		if timedOut(err) {
			settle(models.NodeActionUnknown, "no answer in time; the roll back may be running")
		} else {
			settle(models.NodeActionFailed, systemAgentError(err).Error())
		}
		return nil, systemAgentError(err)
	}
	settle(models.NodeActionOK, "rolling back again")
	return changeView(st), nil
}
