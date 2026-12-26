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

// SELinux and AppArmor changes (the SELinux ones are in sysselinux.go). The first one is the AppArmor mode of one loaded profile: complain (the profile only
// logs what it would block) or enforce (it blocks). Both are done with AppArmor's own tools, which keep the choice
// across restarts, and each is put back by the other, so a change that is not confirmed is rolled back by itself.
// Not offered: writing or loading profile text, disabling AppArmor, or any profile the kernel does not list.

const (
	aaComplain = "aa-complain"
	aaEnforce  = "aa-enforce"
)

var reAAProfile = regexp.MustCompile(`^[A-Za-z0-9_.:+@/~-]{1,200}$`)

type macChange struct{}

// cleanMac checks the request's shape: the action and a profile name that cannot be taken for an option or a path
// trick. The node's own list decides whether the profile exists.
func cleanMac(c *pb.SystemChange) (action, name string, err error) {
	action, name = c.GetMacAction(), strings.TrimSpace(c.GetMacName())
	switch action {
	case "aa_complain", "aa_enforce":
	default:
		return "", "", status.Error(codes.InvalidArgument, `the action must be "aa_complain" or "aa_enforce"`)
	}
	if !reAAProfile.MatchString(name) || strings.HasPrefix(name, "-") || strings.Contains(name, "..") {
		return "", "", status.Error(codes.InvalidArgument, "give a profile name as the node lists it")
	}
	return action, name, nil
}

// aaModeOf is the mode the kernel lists for a profile, and whether it lists it.
func aaModeOf(e sysEnv, name string) (string, bool) {
	a := collectAppArmor(e)
	for _, p := range a.Profiles {
		if p.Name == name {
			return p.Mode, true
		}
	}
	return "", false
}

func (macChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	if isSelinuxAction(c.GetMacAction()) {
		return macChange{}.planSelinux(ctx, e, c)
	}
	action, name, err := cleanMac(c)
	if err != nil {
		return nil, err
	}
	to, tool, back := "complain", aaComplain, aaEnforce
	if action == "aa_enforce" {
		to, tool, back = "enforce", aaEnforce, aaComplain
	}
	p := &pb.SystemChangePlan{Summary: fmt.Sprintf("Put the AppArmor profile %s in %s mode", name, to)}
	a := collectAppArmor(e)
	cur, listed := aaModeOf(e, name)
	p.Before, p.After = name+": "+cur, name+": "+to
	switch {
	case !a.Present:
		p.Refused = "AppArmor is not enabled on this node"
	case !a.Known:
		p.Refused = "the node's profile list could not be read, so nothing is changed"
	case !e.has(tool) || !e.has(back):
		p.Refused = "aa-complain and aa-enforce are missing on this node (the apparmor-utils package)"
	case !listed:
		p.Refused = "the kernel does not list a profile called " + name
	case cur == to:
		p.Refused = name + " is already in " + to + " mode"
	case cur != "enforce" && cur != "complain":
		p.Refused = fmt.Sprintf("%s is in %s mode, and only enforce and complain are switched from here", name, cur)
	}
	p.Steps = []string{tool + " " + name}
	if to == "complain" {
		p.Warnings = []string{"The profile stops blocking: it only logs what it would have blocked, so the program it confines is less protected until you put it back. The choice is kept across restarts."}
		return p, nil
	}
	p.Warnings = []string{"The profile starts blocking whatever it does not allow. A program that does something the profile does not allow will fail, and a service can stop. If the node does not confirm in time, the profile is put back in complain mode by itself. The choice is kept across restarts."}
	p.NeedsAck = p.Refused == ""
	if p.Refused == "" && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
	}
	return p, nil
}

func (macChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	if isSelinuxAction(c.GetMacAction()) {
		return macChange{}.applySelinux(ctx, e, c, s)
	}
	action, name, err := cleanMac(c)
	if err != nil {
		return err
	}
	pl, err := macChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if pl.NeedsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change has a warning; confirm that you have read it")
	}
	if action == "aa_complain" {
		return s.run(ctx, []string{aaEnforce, name}, aaComplain, name)
	}
	return s.run(ctx, []string{aaComplain, name}, aaEnforce, name)
}

func (macChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	if isSelinuxAction(c.GetMacAction()) {
		return macChange{}.verifySelinux(ctx, e, c)
	}
	action, name, err := cleanMac(c)
	if err != nil {
		return err
	}
	want := map[string]string{"aa_complain": "complain", "aa_enforce": "enforce"}[action]
	cur, listed := aaModeOf(e, name)
	if !listed {
		return fmt.Errorf("the kernel does not list %s any more", name)
	}
	if cur != want {
		return fmt.Errorf("%s is in %s mode, not %s", name, cur, want)
	}
	return nil
}
