package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// What kind an update is, and whether the node has to restart. The rule for both: a node that cannot say reports
// "unknown", never "other" or "no", because a plan that treats a missing answer as "nothing to worry about" would skip
// security fixes or restarts without anyone knowing.

const (
	secSecurity = "security"
	secOther    = "other"
	secUnknown  = "unknown"
)

// aptSecurityPocket is a pocket (suite) of a package archive that carries security fixes: Debian's bookworm-security,
// Ubuntu's jammy-security and the Ubuntu Pro ones (jammy-infra-security, jammy-apps-security).
func aptSecurityPocket(p string) bool {
	return p == "security" || strings.HasSuffix(p, "-security")
}

// aptPocketsOf reads the pockets that offer a package from the middle of an "apt list --upgradable" line:
// "curl/jammy-updates,jammy-security 7.81.0 amd64 [upgradable from: 7.80.0]".
func aptPocketsOf(line string) []string {
	_, rest, ok := strings.Cut(line, "/")
	if !ok {
		return nil
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return nil
	}
	return strings.Split(f[0], ",")
}

// aptOrigins reads apt-cache policy: the origin of each pocket (suite) the node's sources offer, and the origins that
// offer a security pocket. An update is "other" only when it comes from an archive that also has a security pocket on
// this node, like -updates or -backports beside -security: a vendor's repository (Docker, Grafana) offers a package
// from a pocket of its own, and the node cannot know whether that is a security fix.
//
// "apt list" shows the suite only, and different archives can share a suite name (Debian and the Raspberry Pi OS archive
// both serve "stable"), so a suite maps to every origin that uses it.
func aptOrigins(ctx context.Context, e sysEnv) (origin map[string]map[string]bool, security map[string]bool) {
	origin, security = map[string]map[string]bool{}, map[string]bool{}
	out, err := e.run(ctx, "apt-cache", "policy")
	if err != nil && len(out) == 0 {
		return origin, security
	}
	for _, l := range strings.Split(string(out), "\n") {
		_, kv, ok := strings.Cut(l, "release ")
		if !ok {
			continue
		}
		var a, o string
		for _, f := range strings.Split(kv, ",") {
			f = strings.TrimSpace(f)
			switch {
			case strings.HasPrefix(f, "a="):
				a = f[2:]
			case strings.HasPrefix(f, "o="):
				o = f[2:]
			}
		}
		if a == "" || o == "" {
			continue
		}
		if origin[a] == nil {
			origin[a] = map[string]bool{}
		}
		origin[a][o] = true
		if aptSecurityPocket(a) {
			security[o] = true
		}
	}
	return origin, security
}

// aptAllSecure says whether every origin that uses a suite name has a security pocket on the node. A suite name that is
// used by an archive without one (or by none the node knows) cannot be told apart, so it is not "other".
func aptAllSecure(origins map[string]bool, security map[string]bool) bool {
	if len(origins) == 0 {
		return false
	}
	for o := range origins {
		if !security[o] {
			return false
		}
	}
	return true
}

// classifyApt marks each update from the pockets it is offered from.
func classifyApt(ctx context.Context, e sysEnv, ups []*pb.PackageUpdateInfo, pockets map[string][]string) {
	var origin map[string]map[string]bool
	var security map[string]bool
	for _, u := range ups {
		u.Security = secUnknown
		ps := pockets[u.GetName()]
		for _, p := range ps {
			if aptSecurityPocket(p) {
				u.Security = secSecurity
				break
			}
		}
		if u.Security == secSecurity || len(ps) == 0 {
			continue
		}
		if origin == nil {
			origin, security = aptOrigins(ctx, e)
		}
		for _, p := range ps {
			if aptAllSecure(origin[p], security) {
				u.Security = secOther
				break
			}
		}
	}
}

// dnfAdvisoryKind reads the type column of "dnf updateinfo list": dnf 4 writes "Important/Sec." for a security
// advisory and "bugfix", "enhancement" or "newpackage" for the others; dnf 5 writes "security" and the same words.
func dnfAdvisoryKind(t string) string {
	l := strings.ToLower(t)
	switch {
	case strings.Contains(l, "/sec") || l == "security":
		return secSecurity
	case l == "bugfix" || l == "enhancement" || l == "newpackage" || l == "unspecified":
		return secOther
	}
	return secUnknown
}

// nevraName is the package name of a "name-[epoch:]version-release.arch" string: the three parts after it are cut off.
func nevraName(nevra string) string {
	if i := strings.LastIndex(nevra, "."); i > 0 {
		nevra = nevra[:i] // .arch
	}
	for k := 0; k < 2; k++ {
		i := strings.LastIndex(nevra, "-")
		if i <= 0 {
			return ""
		}
		nevra = nevra[:i]
	}
	return nevra
}

// parseDnfUpdateinfo reads "dnf updateinfo list" lines ("id type package") into the best kind per package name:
// any security advisory wins over a bugfix one.
func parseDnfUpdateinfo(out []byte) map[string]string {
	kinds := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		name := nevraName(f[len(f)-1])
		if name == "" {
			continue
		}
		k := dnfAdvisoryKind(f[1])
		// A security advisory decides it; otherwise an advisory this code cannot read keeps it unknown.
		switch {
		case kinds[name] == secSecurity:
		case k == secSecurity, kinds[name] == "", kinds[name] == secOther:
			kinds[name] = k
		}
	}
	return kinds
}

// classifyDnf marks each update from the advisories the repositories carry. A package in no advisory is unknown: a
// repository without advisories (or a package it left out) says nothing either way.
func classifyDnf(ctx context.Context, e sysEnv, ups []*pb.PackageUpdateInfo) {
	out, err := e.run(ctx, "dnf", "-q", "updateinfo", "list", "--updates", "--cacheonly")
	kinds := map[string]string{}
	if err == nil || len(out) > 0 {
		kinds = parseDnfUpdateinfo(out)
	}
	for _, u := range ups {
		if k := kinds[u.GetName()]; k != "" {
			u.Security = k
		} else {
			u.Security = secUnknown
		}
	}
}

// markSecurity sets Security on every update of a package manager's list. Package managers that cannot say are all
// "unknown".
func markSecurity(ctx context.Context, e sysEnv, mgr string, ups []*pb.PackageUpdateInfo, pockets map[string][]string) {
	switch mgr {
	case "apt":
		classifyApt(ctx, e, ups, pockets)
	case "dnf":
		classifyDnf(ctx, e, ups)
	default:
		for _, u := range ups {
			u.Security = secUnknown
		}
	}
}

// restartInfo builds the answer to "does the node have to restart".
func restartInfo(state string, reasons []string, unknown string) *pb.RestartInfo {
	return &pb.RestartInfo{State: state, Reasons: reasons, UnknownReason: unknown}
}

// kernelRelease is a Debian-family kernel release split into what changes with each build (the version and the package
// revision) and the flavour (what is left: "-arm64", "-generic", "-cloud-amd64", "+rpt-rpi-v8", "+rpt-rpi-2712").
var kernelRelease = regexp.MustCompile(`^(\d+(?:\.\d+)*)(?:-(\d+))?(.*)$`)

type kernelBuild struct {
	numbers [2]string // version and package revision
	flavour string
}

func parseKernelRelease(r string) (kernelBuild, bool) {
	m := kernelRelease.FindStringSubmatch(strings.TrimSpace(r))
	if m == nil || m[3] == "" {
		return kernelBuild{}, false
	}
	return kernelBuild{numbers: [2]string{m[1], m[2]}, flavour: m[3]}, true
}

func compareNumbers(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q int64
		if i < len(x) && x[i] != "" {
			p, _ = strconv.ParseInt(x[i], 10, 32)
		}
		if i < len(y) && y[i] != "" {
			q, _ = strconv.ParseInt(y[i], 10, 32)
		}
		if p != q {
			if p > q {
				return 1
			}
			return -1
		}
	}
	return 0
}

// kernelNewer says whether kernel build a is later than b. Only builds of the same flavour are compared: the Raspberry
// Pi OS 64-bit images install -v8 and -2712 side by side, and neither is "newer" than the other.
func kernelNewer(a, b kernelBuild) bool {
	if a.flavour != b.flavour {
		return false
	}
	if c := compareNumbers(a.numbers[0], b.numbers[0]); c != 0 {
		return c > 0
	}
	return compareNumbers(a.numbers[1], b.numbers[1]) > 0
}

// newerKernelInstalled returns the newest kernel of the running kernel's flavour under /lib/modules when it is later
// than the one running. known is false when the running kernel's flavour cannot be worked out, so the answer is not
// to be trusted either way.
func newerKernelInstalled(e sysEnv) (installed, running string, known bool) {
	raw, err := os.ReadFile(e.fs.path("/proc/sys/kernel/osrelease"))
	if err != nil {
		return "", "", true // nothing says which kernel runs (a container): there is nothing to compare
	}
	running = strings.TrimSpace(string(raw))
	run, ok := parseKernelRelease(running)
	if !ok {
		return "", running, false
	}
	best := run
	for _, dir := range []string{"/lib/modules", "/usr/lib/modules"} {
		ents, err := os.ReadDir(e.fs.path(dir))
		if err != nil {
			continue
		}
		for _, d := range ents {
			if b, ok := parseKernelRelease(d.Name()); d.IsDir() && ok && kernelNewer(b, best) {
				best, installed = b, d.Name()
			}
		}
	}
	return installed, running, true
}

// aptRestart reads the file the distribution leaves when an update needs a restart. With update-notifier-common
// installed, a missing file means none is needed; without it nothing writes the file, so the node cannot say.
func aptRestart(ctx context.Context, e sysEnv) (state string, reasons []string, unknown string) {
	for _, f := range []string{"/run/reboot-required", "/var/run/reboot-required"} {
		if _, err := os.Stat(e.fs.path(f)); err == nil {
			if raw, err := os.ReadFile(e.fs.path(f + ".pkgs")); err == nil {
				reasons = append(reasons, strings.Fields(string(raw))...)
			}
			return "yes", reasons, ""
		}
	}
	out, err := e.run(ctx, "dpkg-query", "-W", "-f=${db:Status-Abbrev}", "update-notifier-common")
	if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "ii") {
		return "no", nil, ""
	}
	return secUnknown, nil, "update-notifier-common is not installed, so this node does not record that a restart is needed"
}

// dnfRestart asks "dnf needs-restarting -r", which exits 1 when a restart is needed and lists what changed.
func dnfRestart(ctx context.Context, e sysEnv) (state string, reasons []string, unknown string) {
	out, err := e.run(ctx, "dnf", "-q", "needs-restarting", "-r")
	text := string(out)
	for _, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "* ") {
			reasons = append(reasons, strings.TrimSpace(strings.TrimPrefix(t, "* ")))
		}
	}
	switch {
	case err == nil && !strings.Contains(strings.ToLower(text), "no such command"):
		return "no", nil, ""
	case isExit(err, 1) && len(reasons) > 0:
		return "yes", reasons, ""
	case isExit(err, 1) && strings.Contains(text, "Reboot should not be necessary"):
		return "no", nil, ""
	}
	return secUnknown, nil, "dnf needs-restarting is not available on this node (install dnf-plugins-core)"
}

// collectRestart answers whether the node has to restart: the distribution's own record first, and, for apt, a later
// kernel of the running flavour installed than the running one on top of it. dnf's needs-restarting already looks at
// the kernel, and Red Hat style release tags change between builds (el9_3, el9_4), so they are not compared here.
func collectRestart(ctx context.Context, e sysEnv, mgr string) *pb.RestartInfo {
	var state, unknown string
	var reasons []string
	switch mgr {
	case "apt":
		state, reasons, unknown = aptRestart(ctx, e)
		installed, running, known := newerKernelInstalled(e)
		switch {
		case installed != "":
			return restartInfo("yes", append(reasons, "kernel "+installed+" is installed and "+running+" is running"), "")
		case !known && state == "no":
			// The record says no, but a newer kernel of this flavour cannot be ruled out.
			return restartInfo(secUnknown, nil, "the running kernel ("+running+") is not one whose flavour can be told, so a newer kernel cannot be ruled out")
		}
	case "dnf":
		state, reasons, unknown = dnfRestart(ctx, e)
	default:
		state, unknown = secUnknown, "this node's package manager does not say whether a restart is needed"
	}
	return restartInfo(state, reasons, unknown)
}

// isExit says whether err is a command's exit with this status.
func isExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}
