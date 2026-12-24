package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	etcHostname     = "/etc/hostname"
	etcHosts        = "/etc/hosts"
	hostnamectl     = "hostnamectl"
	timedatectl     = "timedatectl"
	timesyncdDropIn = "/etc/systemd/timesyncd.conf.d/pi-controller.conf"
	zoneinfoDir     = "/usr/share/zoneinfo"
	maxNTPServers   = 6
)

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	zoneName  = regexp.MustCompile(`^[A-Za-z0-9_+\-]+(/[A-Za-z0-9_+\-]+){0,2}$`)
	dnsName   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.\-]{0,251}[A-Za-z0-9])?$`)
	hostsLine = regexp.MustCompile(`^127\.0\.1\.1\s`)
)

func useSystemd(e sysEnv) bool { return pathExists(e.fs.path("/run/systemd/system")) }

// ---- hostname ---------------------------------------------------------------

type hostnameChange struct{}

// cleanHostname lower-cases and validates a host name (labels of letters,
// digits and dashes, 253 characters at most).
func cleanHostname(h string) (string, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" || len(h) > maxChangeNameLen {
		return "", status.Error(codes.InvalidArgument, "give a host name of up to 253 characters")
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabel.MatchString(l) {
			return "", status.Errorf(codes.InvalidArgument, "%q is not a valid host name: use letters, digits and dashes, not starting or ending with a dash, up to 63 characters between dots", h)
		}
	}
	return h, nil
}

func (hostnameChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	want, err := cleanHostname(c.GetHostname())
	if err != nil {
		return nil, err
	}
	cur, _ := e.hostname()
	p := &pb.SystemChangePlan{Summary: "Rename this node to " + want, Before: cur, After: want}
	if strings.EqualFold(cur, want) {
		p.Refused = "the node is already called " + want
		return p, nil
	}
	if why := k3sPresent(ctx, e); why != "" {
		p.Refused = "this node runs K3s (" + why + "). After a restart K3s would register under the new name and leave the old node behind in the cluster, and the old name is what the cluster uses to find this node. Leave the cluster first (remove K3s from this node), then rename it."
		return p, nil
	}
	p.Steps = []string{"write " + etcHostname, "set the running host name"}
	if hostsLineIndex(readLines(e.fs.path(etcHosts))) >= 0 {
		p.Steps = append(p.Steps, "update the 127.0.1.1 line in "+etcHosts)
	}
	p.Warnings = []string{
		"Open terminal sessions keep the old name until they are restarted.",
		"A node that announces its name on the network (DHCP, mDNS) will be seen under the new name.",
	}
	return p, nil
}

// k3sPresent says why this node counts as a K3s node, or "" if it does not.
func k3sPresent(ctx context.Context, e sysEnv) string {
	for _, p := range []string{"/etc/systemd/system/k3s.service", "/etc/systemd/system/k3s-agent.service",
		"/usr/local/lib/systemd/system/k3s.service", "/usr/local/lib/systemd/system/k3s-agent.service",
		"/lib/systemd/system/k3s.service", "/lib/systemd/system/k3s-agent.service",
		"/etc/rancher/k3s", "/var/lib/rancher/k3s"} {
		if pathExists(e.fs.path(p)) {
			return "found " + p
		}
	}
	if e.has(systemctl) {
		for _, u := range []string{"k3s", "k3s-agent"} {
			if out, err := e.run(ctx, systemctl, "is-active", u); err == nil && strings.TrimSpace(string(out)) == "active" {
				return u + " is running"
			}
		}
	}
	return ""
}

func readLines(p string) []string {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func hostsLineIndex(lines []string) int {
	for i, l := range lines {
		if hostsLine.MatchString(l) {
			return i
		}
	}
	return -1
}

func (hostnameChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	want, _ := cleanHostname(c.GetHostname())
	cur, _ := e.hostname()
	if err := s.writeFile(etcHostname, []byte(want+"\n"), 0o644); err != nil {
		return err
	}
	if lines := readLines(e.fs.path(etcHosts)); hostsLineIndex(lines) >= 0 {
		lines[hostsLineIndex(lines)] = "127.0.1.1\t" + want
		if err := s.writeFile(etcHosts, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			return err
		}
	}
	set := func(name string) []string {
		if e.has(hostnamectl) && useSystemd(e) {
			return []string{hostnamectl, "set-hostname", name}
		}
		return []string{"hostname", name}
	}
	var undo []string
	if cur != "" {
		undo = set(cur)
	}
	return s.run(ctx, undo, set(want)...)
}

func (hostnameChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	want, _ := cleanHostname(c.GetHostname())
	if got, _ := e.hostname(); !strings.EqualFold(got, want) {
		return fmt.Errorf("the node still reports the name %q", got)
	}
	return nil
}

// ---- timezone ---------------------------------------------------------------

type timezoneChange struct{}

func zoneFile(e sysEnv, zone string) bool {
	fi, err := os.Stat(e.fs.path(filepath.Join(zoneinfoDir, zone)))
	return err == nil && fi.Mode().IsRegular()
}

func (timezoneChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	zone := strings.TrimSpace(c.GetTimezone())
	if !zoneName.MatchString(zone) || strings.Contains(zone, "..") {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a time zone name such as Europe/Berlin", zone)
	}
	cur := collectTime(ctx, e).GetTimezone()
	p := &pb.SystemChangePlan{Summary: "Set the time zone to " + zone, Before: cur, After: zone}
	switch {
	case !zoneFile(e, zone):
		p.Refused = zone + " is not a time zone this node knows (no file in " + zoneinfoDir + ")"
	case zone == cur:
		p.Refused = "the time zone is already " + zone
	}
	if e.has(timedatectl) && useSystemd(e) {
		p.Steps = []string{"timedatectl set-timezone " + zone}
	} else {
		p.Steps = []string{"point /etc/localtime at " + zoneinfoDir + "/" + zone, "write /etc/timezone"}
	}
	p.Warnings = []string{"Logs and schedules that use local time will show the new zone. The clock itself (UTC) does not change."}
	return p, nil
}

func (timezoneChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	zone := strings.TrimSpace(c.GetTimezone())
	cur := collectTime(ctx, e).GetTimezone()
	if e.has(timedatectl) && useSystemd(e) {
		var undo []string
		if cur != "" {
			undo = []string{timedatectl, "set-timezone", cur}
		}
		return s.run(ctx, undo, timedatectl, "set-timezone", zone)
	}
	if err := s.setLink("/etc/localtime", filepath.Join(zoneinfoDir, zone)); err != nil {
		return err
	}
	if pathExists(e.fs.path("/etc/timezone")) {
		return s.writeFile("/etc/timezone", []byte(zone+"\n"), 0o644)
	}
	return nil
}

func (timezoneChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	want := strings.TrimSpace(c.GetTimezone())
	if got := collectTime(ctx, e).GetTimezone(); got != want {
		return fmt.Errorf("the node reports the time zone %q", got)
	}
	return nil
}

// ---- time servers -----------------------------------------------------------

type ntpChange struct{}

// cleanServers validates a list of time or DNS server names or addresses.
func cleanTimeServers(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		if _, err := netip.ParseAddr(s); err != nil && !dnsName.MatchString(s) {
			return nil, status.Errorf(codes.InvalidArgument, "%q is not a host name or an address", s)
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 || len(out) > maxNTPServers {
		return nil, status.Errorf(codes.InvalidArgument, "give between 1 and %d time servers", maxNTPServers)
	}
	return out, nil
}

var chronySourceDir = regexp.MustCompile(`(?m)^\s*sourcedir\s+(\S+)`)

// chronyDropIn is where chrony reads extra servers from, if its configuration has a place for them.
func chronyDropIn(e sysEnv) (dir string, existing []string) {
	for _, p := range []string{"/etc/chrony/chrony.conf", "/etc/chrony.conf"} {
		b, err := os.ReadFile(e.fs.path(p))
		if err != nil {
			continue
		}
		existing = chronyServers(string(b))
		if m := chronySourceDir.FindStringSubmatch(string(b)); m != nil && strings.HasPrefix(m[1], "/etc/") {
			return m[1], existing
		}
		return "", existing
	}
	return "", nil
}

func (ntpChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	servers, err := cleanTimeServers(c.GetNtpServers())
	if err != nil {
		return nil, err
	}
	svc, cur := timeServers(e.fs)
	p := &pb.SystemChangePlan{Summary: "Use these time servers: " + strings.Join(servers, ", "), Before: strings.Join(cur, ", "), After: strings.Join(servers, ", ")}
	switch svc {
	case "systemd-timesyncd":
		p.Steps = []string{"write " + timesyncdDropIn, "restart systemd-timesyncd"}
		if len(cur) > 0 && strings.Join(cur, " ") == strings.Join(servers, " ") {
			p.Refused = "these are already the time servers"
		}
	case "chrony":
		dir, existing := chronyDropIn(e)
		if dir == "" {
			p.Refused = "this node's chrony configuration has no sourcedir folder, so servers cannot be added without editing chrony.conf by hand"
			return p, nil
		}
		p.Steps = []string{"write " + filepath.Join(dir, "pi-controller.sources"), "tell chrony to reload its sources"}
		if len(existing) > 0 {
			p.Warnings = append(p.Warnings, "chrony.conf still lists "+strings.Join(existing, ", ")+", which stay in use alongside these.")
		}
	default:
		p.Refused = "this node has no time service this can change (systemd-timesyncd and chrony are supported)"
	}
	return p, nil
}

func (ntpChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	servers, _ := cleanTimeServers(c.GetNtpServers())
	svc, _ := timeServers(e.fs)
	switch svc {
	case "systemd-timesyncd":
		if err := s.writeFile(timesyncdDropIn, []byte("[Time]\nNTP="+strings.Join(servers, " ")+"\n"), 0o644); err != nil {
			return err
		}
		restart := []string{systemctl, "restart", "systemd-timesyncd"}
		return s.run(ctx, restart, restart...)
	case "chrony":
		dir, _ := chronyDropIn(e)
		var b strings.Builder
		for _, sv := range servers {
			b.WriteString("server " + sv + " iburst\n")
		}
		if err := s.writeFile(filepath.Join(dir, "pi-controller.sources"), []byte(b.String()), 0o644); err != nil {
			return err
		}
		reload := []string{"chronyc", "reload", "sources"}
		if !e.has("chronyc") {
			reload = []string{systemctl, "restart", "chrony"}
		}
		return s.run(ctx, reload, reload...)
	}
	return fmt.Errorf("no time service to change")
}

func (ntpChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	servers, _ := cleanTimeServers(c.GetNtpServers())
	svc, got := timeServers(e.fs)
	if svc == "systemd-timesyncd" && strings.Join(got, " ") != strings.Join(servers, " ") {
		return fmt.Errorf("the node reports the time servers %q", strings.Join(got, " "))
	}
	return nil
}
