package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Rebooting and shutting down a node cannot be rolled back, so the plan says what the node is running, a
// shutdown asks for the node's name, and a node that is busy with an install or a settings change is refused.

const (
	powerReboot   = "reboot"
	powerShutdown = "shutdown"
	bootIDFile    = "/proc/sys/kernel/random/boot_id"
)

// powerDelay is how long the agent waits before it asks systemd, so the answer to the request reaches the
// controller first. It is a variable for tests.
var powerDelay = 3 * time.Second

// powerPendingTTL is how long a scheduled restart blocks new requests when systemctl said yes but the node
// never went down (the restart was cancelled or held back).
var powerPendingTTL = 5 * time.Minute

var (
	powerMu      sync.Mutex
	powerPending string // the action already scheduled, until the node goes down
	powerFlag    atomic.Bool
)

// errPowerPending is what an installer gets when a restart is about to start: it would be cut off.
var errPowerPending = fmt.Errorf("the node is about to restart, so nothing that installs software was started; try again when it is back")

// PlanDigest is a short fingerprint of what a plan told the person, so that an acknowledgement covers exactly
// that and a plan that changed afterwards has to be read again.
func planDigest(p *pb.PowerPlan) string {
	h := sha256.New()
	for _, f := range append([]string{p.Action, p.Hostname, p.Refused, p.ComesBack, p.ComesBackDetail, fmt.Sprint(p.NeedsHostname), fmt.Sprint(p.Trial)}, p.Warnings...) {
		fmt.Fprintf(h, "%d:%s\n", len(f), f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func activeUnit(ctx context.Context, e sysEnv, u string) bool {
	out, _ := fwRun(ctx, e, systemctl, "is-active", u)
	return strings.TrimSpace(string(out)) == "active"
}

// powerWarnings lists what the node is running that a restart would interrupt.
func powerWarnings(ctx context.Context, e sysEnv, action string) []string {
	var w []string
	switch {
	case activeUnit(ctx, e, "k3s"):
		w = append(w, "A K3s server runs here: while this node is down the cluster's API and anything scheduled only here stops. If it is the cluster's only server, the whole cluster is unreachable until it is back.")
	case activeUnit(ctx, e, "k3s-agent"):
		w = append(w, "A K3s agent runs here: its pods stop, and Kubernetes moves them to other nodes after a few minutes if it can.")
	}
	if activeUnit(ctx, e, "pi-controller") {
		w = append(w, "Pi Controller itself runs on this node: this page and the API stop until it is back, and nothing can be started again from here after a shutdown.")
	}
	for _, u := range []string{"docker", "containerd"} {
		if activeUnit(ctx, e, u) {
			w = append(w, "Container software ("+u+") runs here: its containers stop.")
			break
		}
	}
	for _, u := range []string{"nfs-server", "nfs-kernel-server", "smbd", "tgt", "target", "iscsid"} {
		if activeUnit(ctx, e, u) {
			w = append(w, "This node shares or serves storage ("+u+"): machines that use it hang or fail until it is back.")
			break
		}
	}
	if e.has("loginctl") {
		out, _ := fwRun(ctx, e, "loginctl", "list-sessions", "--no-legend")
		n := 0
		for _, l := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(l) != "" {
				n++
			}
		}
		if n > 0 {
			w = append(w, fmt.Sprintf("%d login session(s) are open and will end.", n))
		}
	}
	if netboot, why := detectNetboot(e.fs); netboot {
		if action == powerReboot {
			w = append(w, "This node boots from the network ("+why+"): it comes back only if its boot server is up and answers.")
		} else {
			w = append(w, "This node boots from the network ("+why+"): after a shutdown it also needs its boot server when it is started again.")
		}
	}
	return w
}

// comesBack says whether the node can start again without someone at it.
func comesBack(ctx context.Context, e sysEnv, action string) (string, string) {
	if action == powerReboot {
		return "yes", "a reboot starts the node again by itself"
	}
	if e.has("systemd-detect-virt") {
		out, err := fwRun(ctx, e, "systemd-detect-virt")
		if v := strings.TrimSpace(string(out)); err == nil && v != "" && v != "none" {
			return "unknown", "this is a virtual machine (" + v + "); it can be started again from its host, which this page cannot do"
		}
	}
	if b, err := os.ReadFile(e.fs.path("/proc/device-tree/model")); err == nil && strings.Contains(string(b), "Raspberry Pi") {
		return "no", "a Raspberry Pi stays off until its power is taken away and put back, or a button is pressed; it does not start again by itself"
	}
	return "no", "unless the hardware is set to wake up from the network or a timer, someone has to switch this node on again; this page cannot check that"
}

func planPower(ctx context.Context, e sysEnv, action string) (*pb.PowerPlan, error) {
	return planPowerFor(ctx, e, action, false)
}

// planPowerFor is planPower, and for a trial the reboot that boots once with a staged kernel command line.
func planPowerFor(ctx context.Context, e sysEnv, action string, trial bool) (*pb.PowerPlan, error) {
	if trial && action != powerReboot {
		return nil, status.Error(codes.InvalidArgument, "a trial boot is a reboot")
	}
	if action != powerReboot && action != powerShutdown {
		return nil, status.Errorf(codes.InvalidArgument, "the action must be %q or %q", powerReboot, powerShutdown)
	}
	p := &pb.PowerPlan{Action: action, NeedsHostname: action == powerShutdown, Trial: trial}
	if b, err := os.ReadFile(e.fs.path(bootIDFile)); err == nil {
		p.BootId = strings.TrimSpace(string(b))
	}
	if h, err := e.hostname(); err == nil {
		p.Hostname = h
	}
	p.ComesBack, p.ComesBackDetail = comesBack(ctx, e, action)
	switch {
	case !e.has(systemctl):
		p.Refused = "systemctl is not available, so the node cannot be restarted from here"
	case p.NeedsHostname && p.Hostname == "":
		p.Refused = "the node could not say its own name, so a shutdown cannot be confirmed"
	}
	if p.Refused == "" {
		if msg := changeInFlight(); msg != "" {
			p.Refused = msg + ", and a restart now would cut it off"
		} else if d := formattingNow(); d != "" {
			p.Refused = "the disk " + d + " is being formatted, and a restart now would leave it half erased. Wait until it has finished"
		} else if n := installersRunning(); n > 0 {
			p.Refused = "a K3s or app install is running on this node, and a restart now would cut it off. Wait until it has finished"
		} else if msg := packageWorkBusy(e); msg != "" {
			p.Refused = msg + ". Wait until it has finished: a restart in the middle of an install can leave packages half installed"
		}
	}
	if trial && p.Refused == "" {
		if ok, why := trialStaged(ctx, e); !ok {
			p.Refused = why
		}
	}
	powerMu.Lock()
	if powerPending != "" {
		p.Refused = "a " + powerPending + " has already been asked for and is about to start"
	}
	powerMu.Unlock()
	p.Warnings = powerWarnings(ctx, e, action)
	if trial {
		p.Warnings = append(p.Warnings, "This reboot starts the node once with the staged boot change (a kernel command line or config.txt setting), and keeps the old one as the default. "+trialHangWarning())
	}
	p.Digest = planDigest(p)
	return p, nil
}

// applyPower checks the request against a fresh plan and schedules the restart.
func applyPower(ctx context.Context, e sysEnv, req *pb.PowerRequest) (*pb.PowerStatus, error) {
	p, err := planPowerFor(ctx, e, req.GetAction(), req.GetTrial())
	if err != nil {
		return nil, err
	}
	if p.Refused != "" {
		return nil, status.Error(codes.FailedPrecondition, p.Refused)
	}
	if p.NeedsHostname && req.GetConfirmHostname() != p.Hostname {
		return nil, status.Errorf(codes.InvalidArgument, "type the node's name (%s) to confirm a shutdown", p.Hostname)
	}
	if len(p.Warnings) > 0 && !req.GetAcknowledge() {
		return nil, status.Error(codes.FailedPrecondition, "this node runs things a restart interrupts; say that you have read the warnings to go on")
	}
	if d := req.GetPlanDigest(); d != p.Digest && (d != "" || len(p.Warnings) > 0) {
		return nil, status.Error(codes.FailedPrecondition, "things changed on the node since you looked, read the plan again")
	}
	powerMu.Lock()
	if powerPending != "" {
		powerMu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "a "+powerPending+" has already been asked for")
	}
	powerPending = p.Action
	powerFlag.Store(true)
	powerMu.Unlock()
	// An installer that began between the plan and now is counted by now, or refused by the flag it sees.
	if installersRunning() > 0 {
		clearPowerPending()
		return nil, status.Error(codes.FailedPrecondition, "a K3s or app install has just started on this node, and a restart now would cut it off")
	}
	verb := map[string]string{powerReboot: "reboot", powerShutdown: "poweroff"}[p.Action]
	argv := []string{systemctl, verb}
	var disarm func()
	if p.Trial {
		var aerr error
		if argv, disarm, aerr = armTrialReboot(ctx, e); aerr != nil {
			clearPowerPending()
			return nil, status.Error(codes.FailedPrecondition, "the trial boot could not be prepared, so nothing restarts: "+aerr.Error())
		}
	}
	delay, ttl := powerDelay, powerPendingTTL
	go func() {
		time.Sleep(delay)
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if out, err := e.run(cctx, argv[0], argv[1:]...); err != nil {
			log.Printf("power: %s failed: %v %s", strings.Join(argv, " "), err, firstLine(string(out), nil))
			if disarm != nil {
				disarm()
			}
			clearPowerPending() // it did not start; a new request may be made
			return
		}
		// systemctl said yes. If the node is still up after a while the restart was held back or cancelled.
		time.AfterFunc(ttl, clearPowerPending)
	}()
	return &pb.PowerStatus{Action: p.Action, BootId: p.BootId, AtUnix: time.Now().Unix()}, nil
}

func init() {
	// A disk is not erased while the node is about to restart in the middle of it.
	restartPending = func() string {
		powerMu.Lock()
		defer powerMu.Unlock()
		return powerPending
	}
}

func clearPowerPending() {
	powerMu.Lock()
	powerPending = ""
	powerFlag.Store(false)
	powerMu.Unlock()
}

// PlanPower says what a reboot or shutdown would interrupt.
func (s *AgentService) PlanPower(ctx context.Context, req *pb.PowerRequest) (*pb.PowerPlan, error) {
	return planPower(ctx, realSysEnv(), req.GetAction())
}

// ApplyPower schedules a reboot or shutdown.
func (s *AgentService) ApplyPower(ctx context.Context, req *pb.PowerRequest) (*pb.PowerStatus, error) {
	return applyPower(ctx, realSysEnv(), req)
}
