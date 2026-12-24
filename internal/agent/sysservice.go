package agent

import (
	"context"
	"fmt"
	"path"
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

// guard is a family of units a UI action must not take away.
type guard struct {
	pattern string // path.Match pattern, tested against the lower-case unit name
	why     string
}

// keepRunning units keep the node reachable and managed. They can be started,
// enabled and restarted but not stopped or disabled from the UI: that would
// cut the node off from everything that could undo it. Patterns catch
// instances (wpa_supplicant@wlan0), alternatives (dbus-broker) and the
// versions each distribution uses; every name a unit goes by is tested.
var keepRunning = []guard{
	{"pi-agent*", "the agent that this very action runs through"},
	{"pi-controller*", "the service that runs the UI and API"},
	{"ssh*", "remote login"},
	{"openssh*", "remote login"},
	{"networkmanager*", whyNetwork},
	{"network-manager*", whyNetwork},
	{"networking*", whyNetwork},
	{"network.service", whyNetwork},
	{"systemd-network*", whyNetwork},
	{"ifup@*", whyNetwork},
	{"ifupdown*", whyNetwork},
	{"dhcpcd*", whyNetwork},
	{"connman*", whyNetwork},
	{"netplan*", whyNetwork},
	{"wpa_supplicant*", "the Wi-Fi connection"},
	{"systemd-resolved*", "name lookups"},
	{"systemd-journald*", "system logging"},
	{"dbus*", "the system message bus"},
	{"systemd-logind*", "login sessions"},
	{"systemd-udevd*", "device handling"},
	{"k3s*", "Kubernetes on this node"},
	{"*iscsi*", "network storage"},
	{"rpcbind*", "network storage"},
}

// netbootCritical units carry a network-booted node's root filesystem, so on
// such a node even a restart can freeze it.
var netbootCritical = []guard{
	{"*iscsi*", "the network disk this node boots from"},
	{"multipath*", "the network disk this node boots from"},
	{"rpc*", "the network filesystem this node boots from"},
	{"nfs*", "the network filesystem this node boots from"},
	{"remote-fs*", "network mounts"},
	{"autofs*", "network mounts"},
	{"systemd-network*", whyNetwork},
	{"networkmanager*", whyNetwork},
	{"network-manager*", whyNetwork},
	{"networking*", whyNetwork},
	{"ifup@*", whyNetwork},
	{"ifupdown*", whyNetwork},
	{"dhcpcd*", whyNetwork},
	{"connman*", whyNetwork},
	{"wpa_supplicant*", whyNetwork},
	{"systemd-resolved*", "name lookups"},
}

func matchGuard(guards []guard, names []string) (string, string, bool) {
	for _, n := range names {
		ln := strings.ToLower(n)
		for _, g := range guards {
			if ok, _ := path.Match(g.pattern, ln); ok {
				return n, g.why, true
			}
		}
	}
	return "", "", false
}

// guardService decides whether an action may touch a unit, given every name
// systemd knows it by.
func guardService(names []string, action string, netboot bool) error {
	if action == "stop" || action == "disable" {
		if n, why, hit := matchGuard(keepRunning, names); hit {
			return status.Errorf(codes.FailedPrecondition, "%s is kept running because it provides %s", n, why)
		}
	}
	if netboot && (action == "stop" || action == "disable" || action == "restart") {
		if n, why, hit := matchGuard(netbootCritical, names); hit {
			return status.Errorf(codes.FailedPrecondition, "%s cannot be %s on a node that boots from the network: it provides %s", n, map[string]string{"stop": "stopped", "disable": "disabled", "restart": "restarted"}[action], why)
		}
	}
	return nil
}

const whyNetwork = "the network"

// checkServiceAction validates the shape of a request before anything runs.
func checkServiceAction(unit, action string) error {
	if !unitName.MatchString(unit) {
		return status.Error(codes.InvalidArgument, "that is not a valid service name")
	}
	if !serviceActions[action] {
		return status.Errorf(codes.InvalidArgument, "unknown action %q", action)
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
	state, err := showUnit(ctx, e, unit)
	if err != nil || state["Id"] == "" {
		// If systemd cannot say what this unit really is, it cannot be checked, so it is not touched.
		return nil, status.Errorf(codes.FailedPrecondition, "could not look up %s, so it was left alone", unit)
	}
	if state["LoadState"] == "not-found" {
		return nil, status.Errorf(codes.NotFound, "service %s does not exist on this node", unit)
	}
	names := append([]string{unit, state["Id"]}, strings.Fields(state["Names"])...)
	netboot, _ := detectNetboot(e.fs)
	if err := guardService(names, action, netboot); err != nil {
		return nil, err
	}
	if out, err := e.run(ctx, "systemctl", action, "--", unit); err != nil {
		return nil, status.Errorf(codes.Internal, "systemctl %s %s failed: %v %s", action, unit, err, strings.TrimSpace(string(out)))
	}
	state, err = showUnit(ctx, e, unit)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read %s state: %v", unit, err)
	}
	return &pb.ServiceActionResponse{Service: &pb.ServiceInfo{
		Name: unit, Description: state["Description"], LoadState: state["LoadState"], ActiveState: state["ActiveState"],
		SubState: state["SubState"], EnabledState: state["UnitFileState"],
	}}, nil
}

func showUnit(ctx context.Context, e sysEnv, unit string) (map[string]string, error) {
	out, err := e.run(ctx, "systemctl", "show", "--property=Id,Names,Description,LoadState,ActiveState,SubState,UnitFileState", "--", unit)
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
