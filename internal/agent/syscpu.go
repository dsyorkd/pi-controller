package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The CPU frequency governor: how the kernel picks the clock speed. It is set for every CPU that has one, only to a
// governor the kernel lists as available, and only for now: the setting is gone at the next restart, and keeping it
// across restarts is distribution specific (cpufrequtils, tuned, a udev rule) and is not offered. Each CPU's old
// governor is written back by an unconfirmed change, and by an agent that restarts in the middle of one.

const cpuPolicyGlob = "/sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_governor"

var reGovernor = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

type cpuChange struct{}

// cleanCPU checks the request's shape. userspace is never offered: it needs a speed set by something else.
func cleanCPU(c *pb.SystemChange) (string, error) {
	if c.GetCpuAction() != "set_governor" {
		return "", status.Error(codes.InvalidArgument, `the action must be "set_governor"`)
	}
	g := strings.TrimSpace(c.GetCpuGovernor())
	if !reGovernor.MatchString(g) {
		return "", status.Error(codes.InvalidArgument, "give a governor name as the node lists it")
	}
	return g, nil
}

// cpuPolicies lists the governor files, one per CPU that has frequency scaling.
func cpuPolicies(e sysEnv) []string {
	files, _ := filepath.Glob(e.fs.path(cpuPolicyGlob))
	sort.Strings(files)
	return files
}

// cpuGovernors is each CPU's governor now, keyed by the file's path under the node's root, and the governors that
// every one of them lists as available.
func cpuGovernors(e sysEnv) (now map[string]string, available []string) {
	now = map[string]string{}
	var common map[string]bool
	for _, f := range cpuPolicies(e) {
		rel := "/" + strings.TrimPrefix(strings.TrimPrefix(f, e.fs.root), "/")
		now[rel] = readTrimmed(f)
		list := map[string]bool{}
		for _, g := range strings.Fields(readTrimmed(filepath.Join(filepath.Dir(f), "scaling_available_governors"))) {
			list[g] = true
		}
		if common == nil {
			common = list
			continue
		}
		for g := range common {
			if !list[g] {
				delete(common, g)
			}
		}
	}
	for g := range common {
		available = append(available, g)
	}
	sort.Strings(available)
	return now, available
}

// governorSummary says what the CPUs run now in a few words.
func governorSummary(now map[string]string) string {
	seen := map[string]bool{}
	var out []string
	for _, g := range now {
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "unknown"
	}
	return strings.Join(out, ", ")
}

func (cpuChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	g, err := cleanCPU(c)
	if err != nil {
		return nil, err
	}
	now, available := cpuGovernors(e)
	p := &pb.SystemChangePlan{
		Summary: "Set the CPU frequency governor to " + g + " until the node restarts",
		Before:  "governor: " + governorSummary(now), After: "governor: " + g,
		Steps:   []string{fmt.Sprintf("write %q to the governor of each of the %d CPUs", g, len(now))},
		Refused: cpuRefusal(now, available, g),
	}
	p.Warnings = []string{"This lasts until the node restarts: the governor your system sets at start comes back then. If the node does not confirm in time, the old governors are put back by itself."}
	more, refused := cpuSpeedWarnings(ctx, e, g)
	p.Warnings = append(p.Warnings, more...)
	if p.Refused == "" {
		p.Refused = refused
	}
	return p, nil
}

// cpuRefusal says why the governor cannot be set, or "".
func cpuRefusal(now map[string]string, available []string, g string) string {
	switch {
	case len(now) == 0:
		return "this node has no CPU frequency scaling to change"
	case g == "userspace":
		return "userspace needs another program to set the speed, so it is not offered here"
	case !containsStr(available, g):
		return fmt.Sprintf("the kernel does not list %q for every CPU (available: %s)", g, strings.Join(available, ", "))
	case len(setOf(now)) == 1 && now[firstKey(now)] == g:
		return "the governor is already " + g
	}
	return ""
}

// cpuSpeedWarnings is what running at this speed means, and a refusal when a Raspberry Pi's supply cannot take it.
func cpuSpeedWarnings(ctx context.Context, e sysEnv, g string) (warnings []string, refused string) {
	switch g {
	case "powersave":
		return []string{"The CPU is held at its lowest speed, so everything on the node, including the agent and any cluster work, runs slower."}, ""
	case "performance":
		warnings = []string{"The CPU runs at its top speed all the time, which draws more power and runs hotter."}
		if !isPi(e) {
			return warnings, ""
		}
		th := piThrottle(ctx, e)
		if hasUnderVoltage(th.GetNow()) {
			refused = "the node reports under-voltage right now, and running flat out would make it worse"
		}
		if hasUnderVoltage(th.GetSinceBoot()) {
			warnings = append(warnings, "Under-voltage has happened on this node since it started: check its power supply before running it at full speed.")
		}
		return warnings, refused
	}
	return nil, ""
}

func hasUnderVoltage(flags []string) bool {
	for _, s := range flags {
		if strings.HasPrefix(s, "under-voltage") {
			return true
		}
	}
	return false
}

func setOf(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, v := range m {
		out[v] = true
	}
	return out
}

func firstKey(m map[string]string) string {
	for k := range m {
		return k
	}
	return ""
}

func (cpuChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	g, err := cleanCPU(c)
	if err != nil {
		return err
	}
	pl, err := cpuChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	now, _ := cpuGovernors(e)
	paths := make([]string, 0, len(now))
	for p := range now {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if now[p] == g {
			continue
		}
		if err := s.setSysfs(p, g); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

func (cpuChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	g, err := cleanCPU(c)
	if err != nil {
		return err
	}
	now, _ := cpuGovernors(e)
	for p, have := range now {
		if have != g {
			return fmt.Errorf("%s holds %q, not %q", p, have, g)
		}
	}
	if len(now) == 0 {
		return fmt.Errorf("the node has no CPU frequency scaling any more")
	}
	return nil
}
