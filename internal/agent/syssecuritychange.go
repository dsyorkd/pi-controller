package agent

import (
	"context"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	changeKindSecurity = "security"
	secAutoUpdates     = "auto_updates"
	aptAutoFile        = "/etc/apt/apt.conf.d/99pi-controller-auto-upgrades"
	aptAutoMarker      = "// Written by Pi Controller."
)

var (
	aptTimers = []string{"apt-daily.timer", "apt-daily-upgrade.timer"}
	dnfTimers = []string{"dnf-automatic-install.timer", "dnf-automatic-notifyonly.timer", "dnf-automatic-download.timer", "dnf-automatic.timer"}
)

// dnfOffTimers are the timers "off" switches off: only the ones that install updates, the same ones the reading
// counts. notify-only and download never install, so a person who relies on them keeps them.
func dnfOffTimers(e sysEnv) []string {
	if dnfApplies(e) {
		return []string{dnfTimers[0], dnfTimers[3]}
	}
	return []string{dnfTimers[0]}
}

// aptOurFileProblem says why the file this page writes cannot be used: a file of that name that the person wrote.
func aptOurFileProblem(e sysEnv) string {
	b, err := os.ReadFile(e.fs.path(aptAutoFile))
	switch {
	case err == nil && !strings.HasPrefix(string(b), aptAutoMarker):
		return aptAutoFile + " exists and was not written by Pi Controller, so it is not replaced. Move it away or change it by hand"
	case err != nil && !os.IsNotExist(err):
		return aptAutoFile + " could not be read: " + err.Error()
	}
	return ""
}

// securityChange turns automatic security updates on or off. It writes one file of its own (apt) or switches a
// timer (dnf-automatic), and never edits the person's own configuration.
type securityChange struct{}

type securityWanted struct{ on bool }

func cleanSecurity(c *pb.SystemChange) (securityWanted, error) {
	if strings.TrimSpace(c.GetSecurityAction()) != secAutoUpdates {
		return securityWanted{}, status.Errorf(codes.InvalidArgument, "the security action must be %q, %q, %q, %q or %q", secAutoUpdates, secF2BBan, secF2BUnban, secF2BSet, secF2BReset)
	}
	switch strings.TrimSpace(c.GetSecurityEnabled()) {
	case "yes":
		return securityWanted{on: true}, nil
	case "no":
		return securityWanted{}, nil
	}
	return securityWanted{}, status.Errorf(codes.InvalidArgument, "automatic updates must be turned on (yes) or off (no)")
}

func (securityChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	if isF2BJailAction(c) {
		return f2bJailPlan(ctx, e, c)
	}
	if isFail2banAction(c) {
		return f2bPlan(ctx, e, c)
	}
	w, err := cleanSecurity(c)
	if err != nil {
		return nil, err
	}
	au := securityAutoUpdates(ctx, e)
	p := &pb.SystemChangePlan{Summary: map[bool]string{true: "Turn on automatic security updates", false: "Turn off automatic security updates"}[w.on]}
	state := func(on bool) string { return map[bool]string{true: "on", false: "off"}[on] }
	p.Before, p.After = state(au.Enabled), state(w.on)
	switch {
	case !au.Installed:
		p.Refused = "no automatic update tool is installed (unattended-upgrades on Debian and Ubuntu, dnf-automatic on Fedora, Rocky and Alma). Install it from the Updates section first"
	case au.Tool != "unattended-upgrades" && au.Tool != "dnf-automatic":
		p.Refused = au.Tool + " is installed, but this page only changes unattended-upgrades and dnf-automatic"
	case !au.Known:
		p.Refused = "the node could not say whether automatic updates are on now, so a change is not made blind"
	case au.Enabled == w.on:
		p.Refused = "automatic security updates are already " + state(w.on)
	case !e.has(systemctl):
		p.Refused = "systemctl is not available, so the update timers cannot be switched"
	case au.Tool == "unattended-upgrades":
		p.Refused = aptOurFileProblem(e)
	}
	if p.Refused != "" {
		return p, nil
	}
	switch au.Tool {
	case "unattended-upgrades":
		p.Steps = []string{"write " + aptAutoFile + " (sorted after the distribution's own files, so it wins)"}
		if w.on {
			p.Steps = append(p.Steps, "enable "+strings.Join(aptTimers, " and "))
			p.Warnings = append(p.Warnings, "unattended-upgrades installs what its own configuration allows (by default the distribution's security updates) and may restart services; it does not reboot unless that is set in its configuration")
		} else {
			p.Steps = append(p.Steps, "the timers stay as they are (apt uses them to refresh its lists)")
		}
	case "dnf-automatic":
		if w.on {
			p.Steps = []string{"enable dnf-automatic-install.timer"}
			p.Warnings = append(p.Warnings, "dnf-automatic installs every update unless upgrade_type = security is set in /etc/dnf/automatic.conf, which this page does not edit")
		} else {
			p.Steps = []string{"disable the dnf-automatic timers that install updates (" + strings.Join(dnfOffTimers(e), " and ") + ") if they are enabled; the notify-only and download timers stay as they are"}
		}
	}
	return p, nil
}

func (securityChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	if isF2BJailAction(c) {
		return f2bJailApply(ctx, e, c, s)
	}
	if isFail2banAction(c) {
		return f2bApply(ctx, e, c, s)
	}
	w, err := cleanSecurity(c)
	if err != nil {
		return err
	}
	au := securityAutoUpdates(ctx, e)
	switch au.Tool {
	case "unattended-upgrades":
		if msg := aptOurFileProblem(e); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		// Off writes only the one setting, so it never changes how the person has package-list refreshing.
		body := aptAutoMarker + " Delete this file to go back to the distribution's setting.\n"
		if w.on {
			body += "APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n"
		} else {
			body += "APT::Periodic::Unattended-Upgrade \"0\";\n"
		}
		if err := s.writeFile(aptAutoFile, []byte(body), 0o644); err != nil {
			return err
		}
		if w.on {
			return setTimers(ctx, e, s, aptTimers, true)
		}
		return nil
	case "dnf-automatic":
		if w.on {
			return setTimers(ctx, e, s, dnfTimers[:1], true)
		}
		return setTimers(ctx, e, s, dnfOffTimers(e), false)
	}
	return fmt.Errorf("no automatic update tool to change")
}

// setTimers enables (with --now) or disables the units that are not already in that state, recording for each
// the command that puts it back before running anything.
func setTimers(ctx context.Context, e sysEnv, s *stepper, units []string, enable bool) error {
	for _, u := range units {
		was, known := unitEnabled(ctx, e, u)
		if !known || was == enable {
			continue
		}
		do, undo := "enable", "disable"
		if !enable {
			do, undo = "disable", "enable"
		}
		if err := s.run(ctx, []string{systemctl, undo, "--now", u}, systemctl, do, "--now", u); err != nil {
			return err
		}
	}
	return nil
}

func (securityChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	if isF2BJailAction(c) {
		return f2bJailVerify(ctx, e, c)
	}
	if isFail2banAction(c) {
		return f2bVerify(ctx, e, c)
	}
	w, err := cleanSecurity(c)
	if err != nil {
		return err
	}
	au := securityAutoUpdates(ctx, e)
	if !au.Known {
		return fmt.Errorf("the node could not say whether automatic updates are on")
	}
	if au.Enabled != w.on {
		return fmt.Errorf("the node reports automatic updates %s", map[bool]string{true: "on", false: "off"}[au.Enabled])
	}
	return nil
}
