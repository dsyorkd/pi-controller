package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// SELinux changes that are undone by doing the opposite and that do not outlive a restart: the running mode
// (setenforce) and one boolean's running value (setsebool without -P). Not offered here: the mode in
// /etc/selinux/config, making a boolean permanent, port labels, relabelling, and any switch to or from disabled.
// They go through the same change record as the AppArmor modes, so a change that is not confirmed is put back.

const (
	setenforceBin = "setenforce"
	setseboolBin  = "setsebool"
	getseboolBin  = "getsebool"
)

const (
	selinuxUnproven      = "This has not been tried on a node with SELinux yet: it is tested with stand-in tools only, so treat the automatic put-back as unproven and keep another way into the node."
	selinuxUnprovenShort = "This has not been tried on a node with SELinux yet."
)

var reSeBoolName = regexp.MustCompile(`^[A-Za-z0-9_]{1,100}$`)

func isSelinuxAction(a string) bool {
	switch a {
	case "se_enforce", "se_permissive", "se_bool_on", "se_bool_off":
		return true
	}
	return false
}

// cleanSelinux checks the request's shape: the mode actions take no name, the boolean ones a plain boolean name.
func cleanSelinux(c *pb.SystemChange) (action, name string, err error) {
	action, name = c.GetMacAction(), strings.TrimSpace(c.GetMacName())
	switch action {
	case "se_enforce", "se_permissive":
		if name != "" {
			return "", "", status.Error(codes.InvalidArgument, "a SELinux mode change takes no name")
		}
	case "se_bool_on", "se_bool_off":
		if !reSeBoolName.MatchString(name) {
			return "", "", status.Error(codes.InvalidArgument, "give a boolean name as the node lists it")
		}
	default:
		return "", "", status.Error(codes.InvalidArgument, "unknown SELinux action")
	}
	return action, name, nil
}

// seRunningMode is what the kernel says now: enforcing, permissive, or "" when SELinux is not there.
func seRunningMode(e sysEnv) string {
	if !pathExists(e.fs.path("/sys/fs/selinux/enforce")) {
		return ""
	}
	switch sysfsString(e, "/sys/fs/selinux", "enforce") {
	case "1":
		return "enforcing"
	case "0":
		return "permissive"
	}
	return "unknown"
}

// seAgentUnconfined says whether the agent itself runs under a label that SELinux does not confine, read from
// /proc/self/attr/current (user:role:type:level). Putting SELinux in enforcing mode is undone by the agent running
// setenforce 0, which a confined label may not be allowed to do, so enforcing is offered only when this is true.
// A label that cannot be read, or that is neither unconfined_t nor unconfined_service_t, counts as confined.
func seAgentUnconfined(e sysEnv) (label string, ok bool) {
	b, err := os.ReadFile(e.fs.path("/proc/self/attr/current"))
	if err != nil {
		return "", false
	}
	label = strings.TrimSpace(strings.Trim(string(b), "\x00\n "))
	parts := strings.Split(label, ":")
	if len(parts) < 3 {
		return label, false
	}
	return label, parts[2] == "unconfined_t" || parts[2] == "unconfined_service_t"
}

// seBoolNow reads one boolean's running value with getsebool; listed is false when the node does not know it.
func seBoolNow(ctx context.Context, e sysEnv, name string) (on, listed bool) {
	out, err := e.run(ctx, getseboolBin, name)
	if err != nil && len(out) == 0 {
		return false, false
	}
	m := reBoolean.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil || m[1] != name {
		return false, false
	}
	return m[2] == "on", true
}

func (macChange) planSelinux(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	action, name, err := cleanSelinux(c)
	if err != nil {
		return nil, err
	}
	if action == "se_permissive" || action == "se_enforce" {
		return planSelinuxMode(e, c, action), nil
	}
	return planSelinuxBool(ctx, e, action, name), nil
}

// seModeRefusal says why the running mode cannot be switched to `to`, or "".
func seModeRefusal(e sysEnv, mode, to string) string {
	switch {
	case mode == "":
		return "SELinux is not enabled on this node"
	case !e.has(setenforceBin):
		return "setenforce is missing on this node"
	case mode != "enforcing" && mode != "permissive":
		return "the node's SELinux mode could not be read"
	case mode == to:
		return "SELinux is already " + to
	}
	return ""
}

func planSelinuxMode(e sysEnv, c *pb.SystemChange, action string) *pb.SystemChangePlan {
	mode := seRunningMode(e)
	to, arg := "permissive", "0"
	if action == "se_enforce" {
		to, arg = "enforcing", "1"
	}
	p := &pb.SystemChangePlan{
		Summary: "Put SELinux in " + to + " mode until the node restarts",
		Before:  "SELinux: " + mode, After: "SELinux: " + to,
		Steps:   []string{"setenforce " + arg},
		Refused: seModeRefusal(e, mode, to),
	}
	if to == "permissive" {
		p.Warnings = []string{
			"This is for short-term troubleshooting only: to see whether SELinux is what blocks something. It is not a fix. SELinux stops blocking and only logs what it would have blocked, so everything it confines is less protected until you put it back. This lasts until the node restarts; the mode in /etc/selinux/config is not changed.",
			"Read the denials in the SELinux card, give the program the label or the boolean it needs, and switch back to enforcing. Do not leave SELinux off.",
		}
		return p
	}
	if label, ok := seAgentUnconfined(e); p.Refused == "" && !ok {
		if label == "" {
			p.Refused = "the node's agent label could not be read, so it cannot be told whether the agent could put SELinux back in permissive mode; enforcing is not offered"
		} else {
			p.Refused = "the node's agent runs as " + label + ", which SELinux confines and may not allow to put SELinux back in permissive mode; enforcing is not offered"
		}
	}
	p.Warnings = []string{"SELinux starts blocking whatever its policy does not allow. A program that was only being logged may fail, and a service can stop. If the node does not confirm in time, SELinux is put back in permissive mode by itself. This lasts until the node restarts; the mode in /etc/selinux/config is not changed."}
	p.Warnings = append(p.Warnings, selinuxUnproven)
	p.NeedsAck = p.Refused == ""
	if p.NeedsAck && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
	}
	return p
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func planSelinuxBool(ctx context.Context, e sysEnv, action, name string) *pb.SystemChangePlan {
	to := "on"
	if action == "se_bool_off" {
		to = "off"
	}
	p := &pb.SystemChangePlan{Summary: fmt.Sprintf("Turn the SELinux boolean %s %s until the node restarts", name, to)}
	on, listed := false, false
	switch {
	case seRunningMode(e) == "":
		p.Refused = "SELinux is not enabled on this node"
	case !e.has(getseboolBin) || !e.has(setseboolBin):
		p.Refused = "getsebool and setsebool are missing on this node"
	default:
		on, listed = seBoolNow(ctx, e, name)
		if !listed {
			p.Refused = "the node does not list a boolean called " + name
		}
	}
	p.Before, p.After = name+": "+onOff(on), name+": "+to
	p.Steps = []string{"setsebool " + name + " " + to}
	if p.Refused == "" && onOff(on) == to {
		p.Refused = name + " is already " + to
	}
	p.Warnings = []string{"A boolean changes what SELinux allows for the programs it covers. The change is not made permanent: it lasts until the node restarts, and if the node does not confirm in time it is put back by itself.", selinuxUnprovenShort}
	return p
}

func (macChange) applySelinux(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	action, name, err := cleanSelinux(c)
	if err != nil {
		return err
	}
	pl, err := macChange{}.planSelinux(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if pl.NeedsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change has a warning; confirm that you have read it")
	}
	switch action {
	case "se_permissive":
		return s.run(ctx, []string{setenforceBin, "1"}, setenforceBin, "0")
	case "se_enforce":
		return s.run(ctx, []string{setenforceBin, "0"}, setenforceBin, "1")
	case "se_bool_on":
		return s.run(ctx, []string{setseboolBin, name, "off"}, setseboolBin, name, "on")
	}
	return s.run(ctx, []string{setseboolBin, name, "on"}, setseboolBin, name, "off")
}

func (macChange) verifySelinux(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	action, name, err := cleanSelinux(c)
	if err != nil {
		return err
	}
	switch action {
	case "se_permissive", "se_enforce":
		want := map[string]string{"se_permissive": "permissive", "se_enforce": "enforcing"}[action]
		if got := seRunningMode(e); got != want {
			return fmt.Errorf("SELinux is %s, not %s", got, want)
		}
		return nil
	}
	want := action == "se_bool_on"
	on, listed := seBoolNow(ctx, e, name)
	if !listed {
		return fmt.Errorf("the node does not list %s any more", name)
	}
	if on != want {
		return fmt.Errorf("%s is %s, not %s", name, onOff(on), onOff(want))
	}
	return nil
}
