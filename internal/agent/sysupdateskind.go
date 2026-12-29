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

// aptSecurityConfigured says whether a security pocket is among the node's package sources. Without one, an update that
// is not in a security pocket could still be a security fix from an archive that is not set up here, so it is unknown.
func aptSecurityConfigured(ctx context.Context, e sysEnv) bool {
	out, err := e.run(ctx, "apt-cache", "policy")
	if err != nil && len(out) == 0 {
		return false
	}
	for _, l := range strings.Split(string(out), "\n") {
		if !strings.Contains(l, "release ") {
			continue
		}
		for _, kv := range strings.Split(l[strings.Index(l, "release ")+len("release "):], ",") {
			kv = strings.TrimSpace(kv)
			if (strings.HasPrefix(kv, "a=") || strings.HasPrefix(kv, "n=")) && aptSecurityPocket(kv[2:]) {
				return true
			}
		}
	}
	return false
}

// classifyApt marks each update from the pockets it is offered from.
func classifyApt(ctx context.Context, e sysEnv, ups []*pb.PackageUpdateInfo, pockets map[string][]string) {
	configured := false
	asked := false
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
		if !asked {
			configured, asked = aptSecurityConfigured(ctx, e), true
		}
		if configured {
			u.Security = secOther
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
		switch {
		case kinds[name] == secSecurity:
		case k == secSecurity, kinds[name] == "":
			kinds[name] = k
		case kinds[name] == secUnknown:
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

// numberRun finds the numbers of a kernel release ("6.1.0-18-arm64", "5.14.0-362.8.1.el9_3.x86_64") to compare.
var numberRun = regexp.MustCompile(`\d+`)

// kernelNewer says whether release a is a later kernel than b, reading each as a run of numbers.
func kernelNewer(a, b string) bool {
	x, y := numberRun.FindAllString(a, -1), numberRun.FindAllString(b, -1)
	for i := 0; i < len(x) && i < len(y); i++ {
		p, _ := strconv.ParseInt(x[i], 10, 32)
		q, _ := strconv.ParseInt(y[i], 10, 32)
		if p != q {
			return p > q
		}
	}
	return len(x) > len(y)
}

// newerKernelInstalled returns the newest kernel under /lib/modules when it is later than the one running.
func newerKernelInstalled(e sysEnv) (installed, running string) {
	raw, err := os.ReadFile(e.fs.path("/proc/sys/kernel/osrelease"))
	if err != nil {
		return "", ""
	}
	running = strings.TrimSpace(string(raw))
	for _, dir := range []string{"/lib/modules", "/usr/lib/modules"} {
		ents, err := os.ReadDir(e.fs.path(dir))
		if err != nil {
			continue
		}
		for _, d := range ents {
			if !d.IsDir() {
				continue
			}
			if kernelNewer(d.Name(), running) && (installed == "" || kernelNewer(d.Name(), installed)) {
				installed = d.Name()
			}
		}
	}
	return installed, running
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

// collectRestart answers whether the node has to restart: the distribution's own record first, and a later kernel
// installed than the running one on top of it.
func collectRestart(ctx context.Context, e sysEnv, mgr string) *pb.RestartInfo {
	var state, unknown string
	var reasons []string
	switch mgr {
	case "apt":
		state, reasons, unknown = aptRestart(ctx, e)
	case "dnf":
		state, reasons, unknown = dnfRestart(ctx, e)
	default:
		state, unknown = secUnknown, "this node's package manager does not say whether a restart is needed"
	}
	if installed, running := newerKernelInstalled(e); installed != "" {
		return restartInfo("yes", append(reasons, "kernel "+installed+" is installed and "+running+" is running"), "")
	}
	return restartInfo(state, reasons, unknown)
}

// isExit says whether err is a command's exit with this status.
func isExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}
