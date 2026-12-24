package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// unitName is a systemd service unit name: letters, digits and a few
// separators, ending in .service, never starting with a dash (which a command
// would read as an option).
var unitName = regexp.MustCompile(`^[A-Za-z0-9:_.@\\][A-Za-z0-9:_.@\\-]{0,200}\.service$`)

var serviceActions = map[string]bool{"start": true, "stop": true, "restart": true, "enable": true, "disable": true}

// lockoutUnits keep the node reachable and managed. They can be restarted but
// not stopped or disabled from the UI, because that would cut the node off
// from everything that could undo it.
const whyNetwork = "the network"

var lockoutUnits = map[string]string{
	"pi-agent.service":         "the agent that this very action runs through",
	"pi-controller.service":    "the service that runs the UI and API",
	"ssh.service":              "remote login",
	"sshd.service":             "remote login",
	"networking.service":       whyNetwork,
	"NetworkManager.service":   whyNetwork,
	"systemd-networkd.service": whyNetwork,
	"dhcpcd.service":           whyNetwork,
	"wpa_supplicant.service":   "the Wi-Fi connection",
	"systemd-resolved.service": "name lookups",
	"systemd-journald.service": "system logging",
	"dbus.service":             "the system message bus",
	"systemd-logind.service":   "login sessions",
	"systemd-udevd.service":    "device handling",
}

// checkServiceAction validates a request before anything runs.
func checkServiceAction(unit, action string) error {
	if !unitName.MatchString(unit) {
		return status.Error(codes.InvalidArgument, "that is not a valid service name")
	}
	if !serviceActions[action] {
		return status.Errorf(codes.InvalidArgument, "unknown action %q", action)
	}
	if why, locked := lockoutUnits[unit]; locked && (action == "stop" || action == "disable") {
		return status.Errorf(codes.FailedPrecondition, "%s is kept running because it provides %s", unit, why)
	}
	return nil
}

// ServiceAction starts, stops, restarts, enables or disables one systemd
// service and reports its state afterwards.
func (s *AgentService) ServiceAction(ctx context.Context, req *pb.ServiceActionRequest) (*pb.ServiceActionResponse, error) {
	return doServiceAction(ctx, realSysEnv(), req.GetUnit(), req.GetAction())
}

func doServiceAction(ctx context.Context, e sysEnv, unit, action string) (*pb.ServiceActionResponse, error) {
	if err := checkServiceAction(unit, action); err != nil {
		return nil, err
	}
	if !e.has("systemctl") || !pathExists(e.fs.path("/run/systemd/system")) {
		return nil, status.Error(codes.FailedPrecondition, "this node does not use systemd")
	}
	if state, _ := showUnit(ctx, e, unit); state["LoadState"] == "not-found" || state["LoadState"] == "" {
		return nil, status.Errorf(codes.NotFound, "service %s does not exist on this node", unit)
	}
	if out, err := e.run(ctx, "systemctl", action, "--", unit); err != nil {
		return nil, status.Errorf(codes.Internal, "systemctl %s %s failed: %v %s", action, unit, err, strings.TrimSpace(string(out)))
	}
	state, err := showUnit(ctx, e, unit)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read %s state: %v", unit, err)
	}
	return &pb.ServiceActionResponse{Service: &pb.ServiceInfo{
		Name: unit, Description: state["Description"], LoadState: state["LoadState"], ActiveState: state["ActiveState"],
		SubState: state["SubState"], EnabledState: state["UnitFileState"],
	}}, nil
}

func showUnit(ctx context.Context, e sysEnv, unit string) (map[string]string, error) {
	out, err := e.run(ctx, "systemctl", "show", "--property=Description,LoadState,ActiveState,SubState,UnitFileState", "--", unit)
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("systemctl show: %w", err)
	}
	state := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			state[k] = v
		}
	}
	return state, nil
}

// GetServiceLogs returns the newest journal lines of one service.
func (s *AgentService) GetServiceLogs(ctx context.Context, req *pb.GetServiceLogsRequest) (*pb.GetServiceLogsResponse, error) {
	return serviceLogs(ctx, realSysEnv(), req.GetUnit(), int(req.GetLines()))
}

func serviceLogs(ctx context.Context, e sysEnv, unit string, lines int) (*pb.GetServiceLogsResponse, error) {
	if !unitName.MatchString(unit) {
		return nil, status.Error(codes.InvalidArgument, "that is not a valid service name")
	}
	if lines <= 0 {
		lines = 200
	}
	if lines > 1000 {
		lines = 1000
	}
	if !e.has("journalctl") {
		return nil, status.Error(codes.FailedPrecondition, "journalctl is not installed on this node")
	}
	out, err := e.run(ctx, "journalctl", "--unit", unit, "--lines", fmt.Sprint(lines), "--no-pager", "--output", "short-iso", "--utc")
	if err != nil && len(out) == 0 {
		return nil, status.Errorf(codes.Internal, "journalctl: %v", err)
	}
	var res []string
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if l != "" {
			res = append(res, l)
		}
	}
	return &pb.GetServiceLogsResponse{Lines: res}, nil
}
