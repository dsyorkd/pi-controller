package agent

import (
	"bufio"
	"context"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// SELinux and AppArmor, read only. State comes from the kernel's own files where there are any (selinuxfs,
// securityfs), and from the tools only for what has no file: booleans, local port labels and the audit log.

const (
	maxBooleans    = 600
	maxProfiles    = 400
	maxDenialLines = 10
	denialShown    = 240
)

var (
	reBoolean = regexp.MustCompile(`^([A-Za-z0-9_.-]{1,100})\s+-->\s+(on|off)\s*$`)
	reDenial  = regexp.MustCompile(`avc:\s+denied\s+\{[^}]*\}.*`)
	reAAMode  = regexp.MustCompile(`^(.+?) \(([a-z_ ]+)\)\s*$`)
)

func configValue(e sysEnv, path, key string) string {
	f, err := os.Open(e.fs.path(path))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == key && !strings.HasPrefix(l, "#") {
			return cleanShown(strings.Trim(strings.TrimSpace(v), `"`), 0)
		}
	}
	return ""
}

func collectLSMs(e sysEnv, r *pb.GetAccessControlResponse) {
	b, err := os.ReadFile(e.fs.path("/sys/kernel/security/lsm"))
	if err != nil {
		return
	}
	r.LsmKnown = true
	for _, m := range strings.Split(strings.TrimSpace(string(b)), ",") {
		if m = cleanShown(m, 0); m != "" {
			r.Lsms = append(r.Lsms, m)
		}
	}
}

func collectSelinux(ctx context.Context, e sysEnv) *pb.SelinuxState {
	s := &pb.SelinuxState{Mode: "disabled"}
	s.Present = pathExists(e.fs.path("/sys/fs/selinux")) && pathExists(e.fs.path("/sys/fs/selinux/enforce"))
	s.ConfigMode = strings.ToLower(configValue(e, "/etc/selinux/config", "SELINUX"))
	s.PolicyType = configValue(e, "/etc/selinux/config", "SELINUXTYPE")
	if !s.Present {
		return s
	}
	switch strings.TrimSpace(sysfsString(e, "/sys/fs/selinux", "enforce")) {
	case "1":
		s.Mode = "enforcing"
	case "0":
		s.Mode = "permissive"
	default:
		s.Mode = "unknown"
	}
	selinuxBooleans(ctx, e, s)
	selinuxDenials(ctx, e, s)
	selinuxPorts(ctx, e, s)
	return s
}

func selinuxBooleans(ctx context.Context, e sysEnv, s *pb.SelinuxState) {
	if !e.has("getsebool") || timeRanOut(ctx) {
		return
	}
	out, err := e.run(ctx, "getsebool", "-a")
	if err != nil && len(out) == 0 {
		return
	}
	s.BooleansKnown = true
	for _, l := range strings.Split(string(out), "\n") {
		m := reBoolean.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		if len(s.Booleans) >= maxBooleans {
			s.Truncated = true
			break
		}
		s.Booleans = append(s.Booleans, &pb.SeBoolean{Name: m[1], On: m[2] == "on"})
	}
	sort.Slice(s.Booleans, func(i, j int) bool { return s.Booleans[i].Name < s.Booleans[j].Name })
}

// selinuxDenials counts the access denials in the audit log since boot and keeps the last few. ausearch exits 1
// when nothing matches, which is an answer; any other failure (no auditd, no permission) is "could not tell".
func selinuxDenials(ctx context.Context, e sysEnv, s *pb.SelinuxState) {
	// ausearch exits 1 both for "no matches" and for "could not open the audit log" (its message goes to stderr, which
	// is not read), so the log has to be there before an empty answer can mean "no denials". And with auditd
	// stopped or disabled the kernel sends denials to its own log, so a log nobody is writing to says nothing.
	if !e.has("ausearch") || !auditLogLive(e) || timeRanOut(ctx) {
		return
	}
	out, err := e.run(ctx, "ausearch", "-m", "AVC,USER_AVC", "-ts", "boot", "--raw")
	if err != nil && exitCode(err) != 1 {
		return
	}
	s.DenialsKnown = true
	var all []string
	for _, l := range strings.Split(string(out), "\n") {
		if d := reDenial.FindString(l); d != "" {
			all = append(all, cleanShown(d, denialShown))
		}
	}
	s.DenialCount = toInt32(len(all))
	if len(all) > maxDenialLines {
		all = all[len(all)-maxDenialLines:]
	}
	s.RecentDenials = all
}

// auditLogLive is true when auditd is running (its pid file names a live process) or the audit log has been
// written to since the node booted.
func auditLogLive(e sysEnv) bool {
	st, err := os.Stat(e.fs.path("/var/log/audit/audit.log"))
	if err != nil {
		return false
	}
	for _, p := range []string{"/run/auditd.pid", "/var/run/auditd.pid"} {
		if b, err := os.ReadFile(e.fs.path(p)); err == nil {
			if pid := strings.TrimSpace(string(b)); pid != "" && !strings.ContainsAny(pid, "/.") && pathExists(e.fs.path("/proc/"+pid)) {
				return true
			}
		}
	}
	boot := bootTime(e)
	return !boot.IsZero() && st.ModTime().After(boot)
}

// bootTime is when the node booted, from /proc/stat; zero when it cannot be read.
func bootTime(e sysEnv) time.Time {
	b, err := os.ReadFile(e.fs.path("/proc/stat"))
	if err != nil {
		return time.Time{}
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
				return time.Unix(n, 0)
			}
		}
	}
	return time.Time{}
}

// selinuxPorts lists the port labels added on this node, such as the one a changed SSH port needs.
func selinuxPorts(ctx context.Context, e sysEnv, s *pb.SelinuxState) {
	if !e.has("semanage") || timeRanOut(ctx) {
		return
	}
	out, err := e.run(ctx, "semanage", "port", "-l", "-C")
	if err != nil {
		return
	}
	s.PortsKnown = true
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || strings.HasSuffix(f[0], ":") || f[0] == "SELinux" {
			continue
		}
		s.LocalPorts = append(s.LocalPorts, &pb.SePortLabel{Label: cleanShown(f[0], 0), Protocol: cleanShown(f[1], 0), Ports: cleanShown(strings.Join(f[2:], " "), 0)})
	}
}

func collectAppArmor(e sysEnv) *pb.AppArmorState {
	a := &pb.AppArmorState{}
	a.Present = strings.HasPrefix(strings.ToUpper(sysfsString(e, "/sys/module/apparmor/parameters", "enabled")), "Y")
	if !a.Present {
		return a
	}
	b, err := os.ReadFile(e.fs.path("/sys/kernel/security/apparmor/profiles"))
	if err != nil {
		return a
	}
	a.Known = true
	for _, l := range strings.Split(string(b), "\n") {
		m := reAAMode.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		switch m[2] {
		case "enforce":
			a.EnforceCount++
		case "complain":
			a.ComplainCount++
		default:
			a.OtherCount++
		}
		if len(a.Profiles) >= maxProfiles {
			a.Truncated = true
			continue
		}
		a.Profiles = append(a.Profiles, &pb.AppArmorProfile{Name: cleanShown(m[1], 0), Mode: cleanShown(m[2], 0)})
	}
	sort.Slice(a.Profiles, func(i, j int) bool { return a.Profiles[i].Name < a.Profiles[j].Name })
	return a
}

func collectAccessControl(ctx context.Context, e sysEnv) *pb.GetAccessControlResponse {
	ctx, cancel := withViewDeadline(ctx)
	defer cancel()
	r := &pb.GetAccessControlResponse{Active: "none"}
	collectLSMs(e, r)
	r.Selinux = collectSelinux(ctx, e)
	r.Apparmor = collectAppArmor(e)
	switch {
	case r.Selinux.Present && r.Apparmor.Present:
		r.Active = "selinux"
		r.Warnings = append(r.Warnings, "the kernel shows both SELinux and AppArmor; both are listed")
	case r.Selinux.Present:
		r.Active = "selinux"
	case r.Apparmor.Present:
		r.Active = "apparmor"
	}
	if r.Selinux.Present && r.Selinux.ConfigMode != "" && r.Selinux.ConfigMode != r.Selinux.Mode && r.Selinux.Mode != "unknown" {
		r.Warnings = append(r.Warnings, "SELinux is "+r.Selinux.Mode+" now but /etc/selinux/config sets "+r.Selinux.ConfigMode+" for the next boot")
	}
	if s := r.Selinux; s.Present {
		switch {
		case timeRanOut(ctx) && (!s.BooleansKnown || !s.DenialsKnown || !s.PortsKnown):
			r.Warnings = append(r.Warnings, "some SELinux details were skipped: the time for reading them ran out")
		case !s.DenialsKnown && e.has("ausearch") && !auditLogLive(e):
			r.Warnings = append(r.Warnings, "the audit log is not being written (auditd is not running), so denials are not counted; they may be in the kernel log")
		}
	}
	if r.Active == "apparmor" && !r.Apparmor.Known {
		r.Warnings = append(r.Warnings, "the AppArmor profile list could not be read (it needs root)")
	}
	return r
}

// GetAccessControl reads the node's SELinux and AppArmor state.
func (s *AgentService) GetAccessControl(ctx context.Context, _ *pb.GetAccessControlRequest) (*pb.GetAccessControlResponse, error) {
	return collectAccessControl(ctx, realSysEnv()), nil
}
