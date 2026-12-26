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

// SELinux changes that are undone by doing the opposite and that do not outlive a restart: the running mode
// (setenforce) and one boolean's running value (setsebool without -P). Not offered here: the mode in
// /etc/selinux/config, making a boolean permanent, port labels, relabelling, and any switch to or from disabled.
// They go through the same change record as the AppArmor modes, so a change that is not confirmed is put back.

const (
	setenforceBin = "setenforce"
	setseboolBin  = "setsebool"
	getseboolBin  = "getsebool"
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
	p := &pb.SystemChangePlan{}
	mode := seRunningMode(e)
	switch action {
	case "se_permissive", "se_enforce":
		to, tool := "permissive", "permissive"
		if action == "se_enforce" {
			to, tool = "enforcing", "enforcing"
		}
		p.Summary = "Put SELinux in " + tool + " mode until the node restarts"
		p.Before, p.After = "SELinux: "+mode, "SELinux: "+to
		p.Steps = []string{fmt.Sprintf("setenforce %d", map[string]int{"permissive": 0, "enforcing": 1}[to])}
		switch {
		case mode == "":
			p.Refused = "SELinux is not enabled on this node"
		case !e.has(setenforceBin):
			p.Refused = "setenforce is missing on this node"
		case mode != "enforcing" && mode != "permissive":
			p.Refused = "the node's SELinux mode could not be read"
		case mode == to:
			p.Refused = "SELinux is already " + to
		}
		if to == "permissive" {
			p.Warnings = []string{"SELinux stops blocking and only logs what it would have blocked, so everything it confines is less protected until you put it back. This lasts until the node restarts; the mode in /etc/selinux/config is not changed."}
			return p, nil
		}
		p.Warnings = []string{"SELinux starts blocking whatever its policy does not allow. A program that was only being logged may fail, and a service can stop. If the node does not confirm in time, SELinux is put back in permissive mode by itself. This lasts until the node restarts; the mode in /etc/selinux/config is not changed."}
		if r := c.GetAckRisk(); p.Refused == "" && !r {
			p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
		}
		p.NeedsAck = p.Refused == ""
		return p, nil
	}
	to := "on"
	if action == "se_bool_off" {
		to = "off"
	}
	p.Summary = fmt.Sprintf("Turn the SELinux boolean %s %s until the node restarts", name, to)
	on, listed := false, false
	switch {
	case mode == "":
		p.Refused = "SELinux is not enabled on this node"
	case !e.has(getseboolBin) || !e.has(setseboolBin):
		p.Refused = "getsebool and setsebool are missing on this node"
	default:
		on, listed = seBoolNow(ctx, e, name)
		if !listed {
			p.Refused = "the node does not list a boolean called " + name
		}
	}
	cur := map[bool]string{true: "on", false: "off"}[on]
	p.Before, p.After = name+": "+cur, name+": "+to
	p.Steps = []string{"setsebool " + name + " " + to}
	if p.Refused == "" && cur == to {
		p.Refused = name + " is already " + to
	}
	p.Warnings = []string{"A boolean changes what SELinux allows for the programs it covers. The change is not made permanent: it lasts until the node restarts, and if the node does not confirm in time it is put back by itself."}
	return p, nil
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
		return fmt.Errorf("%s is %s, not %s", name, map[bool]string{true: "on", false: "off"}[on], map[bool]string{true: "on", false: "off"}[want])
	}
	return nil
}
