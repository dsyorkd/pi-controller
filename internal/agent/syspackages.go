package agent

import (
	"context"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxJobPackages = 20
	// maxUpgradeNames is how many names one "upgrade_only" job takes. It is one job, so it is one dry run and one
	// transaction: splitting it would let a later part pull in what the first part did not show.
	maxUpgradeNames = 200

	aptGet         = "apt-get"
	nonInteractive = "--non-interactive"
	noConfirm      = "--noconfirm"
	dpkgLock       = "DPkg::Lock::Timeout=60"
)

// packageName is what every package manager accepts in a name, and it cannot
// start with a dash, so a name is never read as an option.
var packageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:@-]{0,100}$`)

// protectedPatterns are never removed from the UI, whether asked for by name
// or dragged along by another change: losing them cuts the node off, stops it
// booting or breaks the package manager. Matched against lower-case names.
var protectedPatterns = []string{
	"openssh*", "network-manager*", "networkmanager*", "netplan*", "ifupdown*", "dhcpcd*", "connman*", "wpa-supplicant", "wpasupplicant", "wpa_supplicant*",
	"systemd*", "libsystemd*", "dbus*", "udev", "libpam*", "pam", "sudo*", "login", "passwd", "shadow",
	"apt", "apt-*", "dpkg", "dnf*", "rpm", "rpm-*", "apk-tools", "pacman*", "zypper*", "libc6*", "glibc*", "musl*", "busybox*", "bash", "coreutils", "base-files",
	"initramfs-tools*", "dracut*", "grub*", "u-boot*", "raspberrypi-bootloader*", "raspberrypi-sys-mods", "raspi-firmware", "raspi-config", "linux-firmware*", "firmware-*",
	"k3s*", "pi-agent*",
	// Kernel meta packages follow the kernel; the running kernel itself is checked separately.
	"linux-image", "linux-image-amd64", "linux-image-arm64", "linux-image-armmp*", "linux-image-rpi*", "linux-image-raspi*", "linux-image-generic*", "linux-image-cloud*",
	"raspberrypi-kernel*", "linux", "linux-lts", "linux-rpi*",
}

// netbootProtectedPatterns carry a network-booted node's root filesystem.
var netbootProtectedPatterns = []string{
	"open-iscsi*", "iscsi-initiator-utils*", "nfs-common", "nfs-utils*", "multipath-tools*", "rpcbind*", "libnfs*", "autofs*", "cifs-utils",
}

// protectCtx is what a node's state adds to the protected list.
type protectCtx struct {
	kernelRelease string // /proc/sys/kernel/osrelease, for example 6.1.0-18-arm64
	netboot       bool
}

func newProtectCtx(e sysEnv) protectCtx {
	netboot, _ := detectNetboot(e.fs)
	b, _ := os.ReadFile(e.fs.path("/proc/sys/kernel/osrelease"))
	return protectCtx{kernelRelease: strings.TrimSpace(string(b)), netboot: netboot}
}

var kernelFamily = regexp.MustCompile(`^(linux-(image|modules|modules-extra|headers|kbuild)|kernel(-core|-modules(-core|-extra)?)?|linux-(rpi|lts|zen|hardened)[a-z0-9-]*)-?`)

// protectedReason says why a package must stay, or "" when it may go. version
// is empty where the package manager does not report it.
func (c protectCtx) protectedReason(name, version string) string {
	n := strings.ToLower(name)
	for _, p := range protectedPatterns {
		if ok, _ := path.Match(p, n); ok {
			return "it is needed to keep the node reachable, bootable or manageable"
		}
	}
	if c.netboot {
		for _, p := range netbootProtectedPatterns {
			if ok, _ := path.Match(p, n); ok {
				return "this node boots from the network and needs it"
			}
		}
	}
	// The kernel that is running, by release in the name (Debian) or in the version (Fedora, Arch).
	if rel := strings.ToLower(c.kernelRelease); rel != "" && kernelFamily.MatchString(n) {
		if strings.Contains(n, rel) || (version != "" && strings.Contains(rel, strings.ToLower(version))) {
			return "it is the running kernel"
		}
	}
	return ""
}

// removal is something a simulated change would take off the node.
type removal struct{ name, version string }

// pkgCommand builds the real command and the simulation for an action. Nothing
// goes through a shell; names are validated before this is called. The
// simulation is nil where the manager cannot remove anything unasked.
func pkgCommand(mgr, action string, pkgs []string) (argv, sim []string, err error) {
	var base, simBase []string
	if action == "downgrade" && mgr != "apt" && mgr != "dnf" {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "restore points are not supported with %q", mgr)
	}
	if action == "upgrade_only" && mgr != "apt" && mgr != "dnf" {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "upgrading only the named packages is not supported with %q", mgr)
	}
	switch mgr {
	case "apt":
		conf := []string{"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", dpkgLock}
		switch action {
		case "refresh":
			base = []string{aptGet, "update", "-o", dpkgLock}
		case "install", "downgrade", "upgrade_only":
			base = append([]string{aptGet, "install", "-y"}, conf...)
			if action == "downgrade" {
				base = append(base, "--allow-downgrades")
			}
			if action == "upgrade_only" {
				base = append(base, "--only-upgrade") // never installs a package that is not installed
			}
		case "remove":
			base = append([]string{aptGet, "remove", "-y"}, conf...)
		case "upgrade_all":
			base = append([]string{aptGet, "upgrade", "-y"}, conf...)
		}
		if action != "refresh" {
			simBase = append([]string{aptGet, "-s", base[1]}, base[3:]...)
		}
		// The dry run must show what would be removed, so only the real command refuses removals.
		if action == "install" || action == "upgrade_all" || action == "downgrade" || action == "upgrade_only" {
			base = append(base, "--no-remove")
		}
	case "dnf":
		verb := map[string]string{"install": "install", "remove": "remove", "upgrade_all": "upgrade", "downgrade": "downgrade", "upgrade_only": "upgrade"}[action]
		if action == "refresh" {
			base = []string{"dnf", "-y", "makecache"}
		} else {
			base = []string{"dnf", "-y", verb}
			simBase = []string{"dnf", "--assumeno", verb}
		}
	case "apk":
		verb := map[string]string{"install": "add", "remove": "del", "upgrade_all": "upgrade"}[action]
		if action == "refresh" {
			base = []string{"apk", "update"}
		} else {
			base = []string{"apk", verb}
			simBase = []string{"apk", verb, "--simulate"}
		}
	case "pacman":
		switch action {
		case "refresh":
			return nil, nil, status.Error(codes.FailedPrecondition, "pacman refreshes its lists while upgrading; use upgrade all")
		case "install":
			base = []string{"pacman", "-S", noConfirm, "--needed"}
		case "remove":
			base = []string{"pacman", "-R", noConfirm}
			simBase = []string{"pacman", "-Rp", "--print-format", "%n %v"}
		case "upgrade_all":
			base = []string{"pacman", "-Syu", noConfirm}
		}
		// With --noconfirm, pacman answers "no" to removing a conflicting package, so only -R needs simulating.
	case "zypper":
		verb := map[string]string{"install": "install", "remove": "remove", "upgrade_all": "update"}[action]
		if action == "refresh" {
			base = []string{"zypper", nonInteractive, "refresh"}
		} else {
			base = []string{"zypper", nonInteractive, verb}
			simBase = []string{"zypper", nonInteractive, verb, "--dry-run"}
		}
	default:
		return nil, nil, status.Errorf(codes.FailedPrecondition, "package management is not supported for %q", mgr)
	}
	names := []string(nil)
	if action == "install" || action == "remove" || action == "downgrade" || action == "upgrade_only" {
		names = pkgs
	}
	argv = append(append([]string{}, base...), names...)
	if simBase != nil {
		sim = append(append([]string{}, simBase...), names...)
	}
	return argv, sim, nil
}

// checkPackageJob validates a request before anything runs.
func checkPackageJob(action string, pkgs []string, c protectCtx) error {
	switch action {
	case "refresh", "upgrade_all":
		if len(pkgs) > 0 {
			return status.Errorf(codes.InvalidArgument, "%s takes no package names", action)
		}
		return nil
	case "install", "remove", "downgrade", "upgrade_only":
	default:
		return status.Errorf(codes.InvalidArgument, "unknown action %q", action)
	}
	most := maxJobPackages
	if action == "downgrade" {
		most = maxDowngradeNames
	}
	if action == "upgrade_only" {
		most = maxUpgradeNames
	}
	if len(pkgs) == 0 || len(pkgs) > most {
		return status.Errorf(codes.InvalidArgument, "give between 1 and %d package names", most)
	}
	for _, p := range pkgs {
		if !packageName.MatchString(p) {
			return status.Errorf(codes.InvalidArgument, "%q is not a valid package name", p)
		}
		if action == "remove" {
			if why := c.protectedReason(p, ""); why != "" {
				return status.Errorf(codes.FailedPrecondition, "%s is kept installed: %s", p, why)
			}
		}
		if action == "downgrade" {
			if why := c.protectedReason(p, ""); why != "" {
				return status.Errorf(codes.FailedPrecondition, "%s is not put back to an older version from here: %s", p, why)
			}
		}
	}
	return nil
}

// simulate runs the package manager's own dry run and refuses the job if it
// would remove anything protected. If the dry run cannot be run or read, the
// job does not run: an unknown effect is not a safe one.
func simulate(ctx context.Context, e sysEnv, mgr string, sim []string, c protectCtx) error {
	_, err := simulatePlan(ctx, e, mgr, sim, c, nil)
	return err
}

// simulatePlan is simulate, and also returns the plan's fingerprint (see
// planNames) so the job can check that the plan has not changed when it runs.
//
// only, when it is not nil, are the packages the request names: a plan that would touch any other package is refused.
func simulatePlan(ctx context.Context, e sysEnv, mgr string, sim []string, c protectCtx, only []string) (string, error) {
	return simulatePlanWith(ctx, e, mgr, sim, c, only, false)
}

// notInstalledName finds apt's "Skipping x, it is not installed and only upgrades are requested".
var notInstalledName = regexp.MustCompile(`(?m)^Skipping (\S+), it is not installed and only upgrades are requested`)

// simulatePlanWith is simulatePlan; with upgrade true the named packages may also be absent from the plan (an
// upgrade of a package that is already current does nothing), while anything else in it is refused, listed by name.
func simulatePlanWith(ctx context.Context, e sysEnv, mgr string, sim []string, c protectCtx, only []string, upgrade bool) (string, error) {
	if sim == nil {
		return "", nil
	}
	out, err := e.run(ctx, sim[0], sim[1:]...)
	rems, ok := parseRemovals(mgr, out, err)
	if !ok {
		return "", status.Errorf(codes.FailedPrecondition, "could not work out what this change would do (%s), so it was not run", firstLine(string(out), err))
	}
	for _, r := range rems {
		if why := c.protectedReason(r.name, r.version); why != "" {
			return "", status.Errorf(codes.FailedPrecondition, "this change would also remove %s, which is kept installed: %s", r.name, why)
		}
	}
	if only != nil && upgrade {
		// apt skips a name that is not installed instead of failing; an upgrade of nothing is a mistake, not a success
		if m := notInstalledName.FindStringSubmatch(string(out)); m != nil {
			return "", status.Errorf(codes.FailedPrecondition, "%s is not installed, so it cannot be upgraded, and nothing was changed", m[1])
		}
		extra, why := extraChanges(mgr, out, only)
		if why != "" {
			return "", status.Errorf(codes.FailedPrecondition, "could not check what else this upgrade would change (%s), so it was not run", why)
		}
		if len(extra) > 0 {
			return "", status.Errorf(codes.FailedPrecondition, "upgrading %s would also change %s, which are not part of the plan and not in the restore point, so nothing was changed. Update everything (all updates) to cover them", strings.Join(only, ", "), strings.Join(extra, ", "))
		}
	} else if only != nil {
		extra, why := otherChanges(mgr, out, only)
		if why != "" {
			return "", status.Errorf(codes.FailedPrecondition, "could not check what else this change would do (%s), so it was not run", why)
		}
		if len(extra) > 0 {
			return "", status.Errorf(codes.FailedPrecondition, "this change would also change %s, which was not asked for, so nothing was changed", strings.Join(extra, ", "))
		}
	}
	return planNames(mgr, string(out)), nil
}

// planAwk is, for each package manager, an awk program that prints the names
// of the packages a dry run would remove. The job's script runs it just before
// the real command and compares the result with the plan checked at the start,
// so only the removals decide: times, speeds, sizes and the order of messages
// on stdout and stderr never make a job refuse to run. planNames does the same
// in Go and a test runs both over real output of each package manager.
var planAwk = map[string]string{
	"apt":    `/^Remv /{print $2}`,
	"apk":    `{for(i=1;i<NF;i++) if($i=="Purging") print $(i+1)}`,
	"pacman": `NF>0 && $0 !~ /^(error|warning|::)/{print $1}`,
	"zypper": `/going to be REMOVED/{s=1;next} NF==0{s=0} s{for(i=1;i<=NF;i++) print $i}`,
	"dnf": `/^ *Removing[^:]*:$/{s=1;w=0;next} /^ *(Installing|Upgrading|Downgrading|Replacing|Reinstalling)[^:]*:$/ || /^ *Transaction Summary/ || NF==0{s=0;w=0} ` +
		`s && w{w=0;next} s && $1!="Package" && $1!="Arch" && $1 !~ /^=/{print $1; if (NF==1) w=1}`,
}

// planNames is the sorted, de-duplicated list of package names a dry run would
// remove, one per line: the form the script's awk and sort produce.
func planNames(mgr, out string) string {
	rems, _ := parseRemovals(mgr, []byte(out), nil)
	seen := map[string]bool{}
	var names []string
	for _, r := range rems {
		if r.name != "" && !seen[r.name] {
			seen[r.name] = true
			names = append(names, r.name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, "\n") + "\n"
}

// shQuote quotes one word for /bin/sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func shJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shQuote(a)
	}
	return strings.Join(q, " ")
}

// installedProtected lists the installed rpm packages that must stay, so dnf
// can be told (protected_packages) to refuse removing them whatever a later
// dependency change says.
func installedProtected(ctx context.Context, e sysEnv, c protectCtx) []string {
	out, err := e.run(ctx, "rpm", "-qa", "--qf", "%{NAME}\\n")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var names []string
	for _, n := range strings.Fields(string(out)) {
		if !seen[n] && packageName.MatchString(n) && c.protectedReason(n, "") != "" {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// withDnfProtection tells dnf which packages it may never remove.
func withDnfProtection(argv []string, names []string) []string {
	if len(names) == 0 || len(argv) < 2 {
		return argv
	}
	return append([]string{argv[0], "--setopt=protected_packages=" + strings.Join(names, ",")}, argv[1:]...)
}

func firstLine(out string, err error) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	if err != nil {
		return err.Error()
	}
	return "no output"
}

var (
	aptRemv     = regexp.MustCompile(`^Remv (\S+)(?: \[([^\]]+)\])?`)
	apkPurge    = regexp.MustCompile(`Purging (\S+) \(([^)]*)\)`)
	apkPurgeOld = regexp.MustCompile(`Purging (\S+?)-(\d\S*)`)
	zyppHeader  = regexp.MustCompile(`(?i)^The following (\d+ )?(packages?|patterns?)[^:]* (is|are) going to be REMOVED`)
)

// parseRemovals reads a dry run's output. ok is false when the output is not
// something it recognises as a completed dry run.
func parseRemovals(mgr string, out []byte, runErr error) ([]removal, bool) {
	text := string(out)
	var rems []removal
	switch mgr {
	case "apt":
		if runErr != nil {
			return nil, false
		}
		for _, l := range strings.Split(text, "\n") {
			if m := aptRemv.FindStringSubmatch(l); m != nil {
				rems = append(rems, removal{m[1], m[2]})
			}
		}
		return rems, true
	case "dnf":
		// --assumeno ends with "Operation aborted." and exit 1; "Nothing to do." exits 0.
		if !strings.Contains(text, "Transaction Summary") && !strings.Contains(text, "Nothing to do") {
			return nil, false
		}
		section, wrapped := false, false
		for _, l := range strings.Split(text, "\n") {
			t := strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(t, "Removing"), strings.HasPrefix(t, "Removing dependent"), strings.HasPrefix(t, "Removing unused"):
				section, wrapped = strings.HasSuffix(t, ":"), false
				continue
			case t == "" || strings.HasPrefix(t, "Transaction Summary") || strings.HasPrefix(t, "Installing") || strings.HasPrefix(t, "Upgrading") || strings.HasPrefix(t, "Downgrading") || strings.HasPrefix(t, "Replacing"):
				section, wrapped = false, false
			}
			if !section || strings.HasPrefix(t, "=") || strings.HasPrefix(t, "Package ") || strings.HasPrefix(t, "Arch") {
				continue
			}
			f := strings.Fields(t)
			if wrapped { // the rest of a row whose long name had a line to itself
				wrapped = false
				if len(rems) > 0 && len(f) >= 2 {
					rems[len(rems)-1].version = f[1]
				}
				continue
			}
			switch {
			case len(f) >= 3:
				rems = append(rems, removal{f[0], f[2]})
			case len(f) == 1: // dnf4 puts a long name alone on its line and the rest on the next
				rems = append(rems, removal{f[0], ""})
				wrapped = true
			case len(f) >= 1:
				rems = append(rems, removal{f[0], ""})
			}
		}
		return rems, true
	case "apk":
		if runErr != nil {
			return nil, false
		}
		for _, l := range strings.Split(text, "\n") {
			// apk 2.14 prints "Purging name (version)"; older versions print "name-version".
			if m := apkPurge.FindStringSubmatch(l); m != nil {
				rems = append(rems, removal{m[1], m[2]})
			} else if m := apkPurgeOld.FindStringSubmatch(l); m != nil {
				rems = append(rems, removal{m[1], m[2]})
			}
		}
		return rems, true
	case "pacman":
		if runErr != nil {
			return nil, false
		}
		for _, l := range strings.Split(text, "\n") {
			if f := strings.Fields(l); len(f) >= 1 && !strings.HasPrefix(l, "error") && !strings.HasPrefix(l, "warning") && !strings.HasPrefix(l, "::") {
				v := ""
				if len(f) > 1 {
					v = f[1]
				}
				rems = append(rems, removal{f[0], v})
			}
		}
		return rems, true
	case "zypper":
		if runErr != nil {
			return nil, false
		}
		lines := strings.Split(text, "\n")
		for i := 0; i < len(lines); i++ {
			if !zyppHeader.MatchString(strings.TrimSpace(lines[i])) {
				continue
			}
			for i++; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
				for _, n := range strings.Fields(lines[i]) {
					rems = append(rems, removal{n, ""})
				}
			}
		}
		return rems, true
	}
	return nil, false
}
