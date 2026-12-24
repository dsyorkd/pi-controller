package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// SSH changes. One drop-in file, written where sshd reads them, holds what this page sets; the person's own
// configuration is never edited. sshd uses the first value it reads, so a drop-in is only in effect when
// nothing read before it sets the same keyword, and the plan says when that is not so. A change that would
// leave nobody able to log in is refused, judged by what sshd itself says it does (sshd -T), and anything
// that could not be told is a refusal, not a guess.

const (
	changeKindSSH = "ssh"
	sshDropIn     = sshDropinDir + "/00-pi-controller.conf"
	sshMark       = "# Managed by Pi Controller. Change it from the node's page; a copy of a hand edit is kept when it is replaced."
)

type sshWanted struct {
	password, rootLogin string
	port                int
}

func cleanSSH(c *pb.SystemChange) (sshWanted, error) {
	var w sshWanted
	if a := strings.TrimSpace(c.GetSshAction()); a != "set" {
		return w, status.Errorf(codes.InvalidArgument, "the SSH action must be set")
	}
	switch v := strings.TrimSpace(c.GetSshPasswordAuth()); v {
	case "", "yes", "no":
		w.password = v
	default:
		return w, status.Errorf(codes.InvalidArgument, "password login must be yes or no")
	}
	switch v := strings.TrimSpace(c.GetSshRootLogin()); v {
	case "", "no", "prohibit-password":
		w.rootLogin = v
	default:
		return w, status.Errorf(codes.InvalidArgument, "root login can be set to no or prohibit-password from here")
	}
	if v := strings.TrimSpace(c.GetSshPort()); v != "" {
		n, err := strconv.ParseUint(v, 10, 16)
		if err != nil || n == 0 {
			return w, status.Errorf(codes.InvalidArgument, "the port must be a number from 1 to 65535")
		}
		w.port = int(n)
	}
	if w.password == "" && w.rootLogin == "" && w.port == 0 {
		return w, status.Errorf(codes.InvalidArgument, "nothing to change")
	}
	return w, nil
}

type sshPlanned struct {
	plan     *pb.SystemChangePlan
	content  string
	fwW      fwWanted
	fwCmds   []fwCmd
	label    []fwCmd // the SELinux label for a new port
	reload   []string
	before   *pb.GetSSHResponse
	bin      string
	wantPort bool
}

func (w sshWanted) content() string {
	var b strings.Builder
	b.WriteString(sshMark + "\n")
	if w.password != "" {
		b.WriteString("PasswordAuthentication " + w.password + "\n")
	}
	if w.rootLogin != "" {
		b.WriteString("PermitRootLogin " + w.rootLogin + "\n")
	}
	if w.port != 0 {
		b.WriteString("Port " + strconv.Itoa(w.port) + "\n")
	}
	return b.String()
}

func sshSummary(w sshWanted) string {
	var parts []string
	if w.password != "" {
		parts = append(parts, map[string]string{"yes": "allow", "no": "turn off"}[w.password]+" password login")
	}
	if w.rootLogin != "" {
		parts = append(parts, "root login "+w.rootLogin)
	}
	if w.port != 0 {
		parts = append(parts, "SSH port "+strconv.Itoa(w.port))
	}
	s := strings.Join(parts, ", ")
	return strings.ToUpper(s[:1]) + s[1:]
}

type sshChange struct{}

func (sshChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanSSH(c)
	if err != nil {
		return nil, err
	}
	return planSSH(ctx, e, w).plan, nil
}

// sshWayIn lists who could still log in once the change is made: an account sshd lets in by key, with a key
// whose files sshd would accept, and the right to use sudo (root counts when root may log in by key). What
// could not be told about an account does not count.
func sshWayIn(r *pb.GetSSHResponse, rootLogin string, includeRoot bool) []string {
	var out []string
	for _, u := range r.Users {
		if !u.Answered || !u.Allowed || u.AddressDependent || u.PubkeyAuth != "yes" || len(u.Keys) == 0 {
			continue
		}
		bad := false
		for _, w := range u.Warnings {
			for _, s := range []string{"written by others", "belongs to someone else", "symbolic link", "not a regular file", "network or FUSE", "in time", "would not say"} {
				bad = bad || strings.Contains(w, s)
			}
		}
		if bad {
			continue
		}
		if u.Name == "root" {
			rl := rootLogin
			if rl == "" {
				rl = u.RootLogin
			}
			if !includeRoot || rl == "no" || rl == "" {
				continue
			}
		} else if !u.Sudo {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%s)", u.Name, u.Keys[0].Fingerprint))
	}
	return out
}

func planSSH(ctx context.Context, e sysEnv, w sshWanted) *sshPlanned {
	pl := &sshPlanned{plan: &pb.SystemChangePlan{Summary: sshSummary(w)}, wantPort: w.port != 0}
	p := pl.plan
	refuse := func(format string, a ...any) *sshPlanned {
		p.Refused = fmt.Sprintf(format, a...)
		return pl
	}
	pl.bin = sshdBinary(e)
	if pl.bin == "" {
		return refuse("no SSH server is installed on this node")
	}
	r := collectSSH(ctx, e)
	pl.before = r
	if !r.SettingsKnown {
		return refuse("sshd would not say what it does (it needs root and a readable configuration), so the effect of a change cannot be checked")
	}
	if !r.ConfigValid {
		return refuse("sshd does not accept its configuration now (%s), so a change could not be loaded", r.ConfigError)
	}
	cfg := readSSHConfig(e)
	if !cfg.dropins {
		return refuse("the main configuration does not include %s, so a drop-in file there would not be read. This page does not edit your own configuration: add the line `Include %s/*.conf` at the top of %s yourself", sshDropinDir, sshDropinDir, sshMainConfig)
	}
	if b, err := os.ReadFile(e.fs.path(sshDropIn)); err == nil && !strings.Contains(string(b), sshMark) {
		return refuse("%s already exists and was not made by this page, so it is not replaced", sshDropIn)
	}
	// sshd uses the first value it reads: anything read before the drop-in that sets the same keyword wins.
	insertAt := cfg.dropinAt
	for i, l := range cfg.lines {
		if i >= cfg.dropinAt && strings.HasPrefix(l.file, sshDropinDir+"/") && l.file < sshDropIn {
			insertAt = i + 1
		}
	}
	for _, k := range []struct{ key, val string }{{"passwordauthentication", w.password}, {"permitrootlogin", w.rootLogin}} {
		if k.val == "" {
			continue
		}
		for i, l := range cfg.lines {
			if l.key == k.key && !l.inMatch && l.file != sshDropIn && i < insertAt {
				return refuse("%s:%d sets %s before the drop-in is read, and sshd uses the first value it finds, so this change would have no effect. Change that line yourself", l.file, l.line, k.key)
			}
		}
	}
	for _, l := range cfg.lines {
		if l.inMatch && (l.key == "passwordauthentication" && w.password != "" || l.key == "permitrootlogin" && w.rootLogin != "") {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s:%d sets %s inside a Match block, which can still override this for some users", l.file, l.line, l.key))
		}
	}
	am := strings.Join(sshEffectiveOf(ctx, e, pl.bin)["authenticationmethods"], " ")
	if w.password == "no" || w.rootLogin == "no" {
		if am != "" && am != "any" && (strings.Contains(am, "password") || strings.Contains(am, "keyboard-interactive")) {
			return refuse("sshd requires %q to log in, which this page cannot judge, so passwords are not turned off or root login closed from here", am)
		}
		if len(r.OtherLoginSources) > 0 {
			p.Warnings = append(p.Warnings, "keys or certificates may also come from "+strings.Join(r.OtherLoginSources, "; ")+"; only the keys listed on the page are counted as a way in")
		}
		ways := sshWayIn(r, w.rootLogin, w.rootLogin != "no")
		if len(ways) == 0 {
			return refuse("no account that can use sudo has an authorized key that sshd accepts, so %s could leave nobody able to log in. Add a key for such an account first", map[bool]string{true: "turning passwords off", false: "closing root login"}[w.password == "no"])
		}
		p.KeptOpen = []string{"a way in by key: " + strings.Join(ways, ", ")}
		p.Warnings = append(p.Warnings, "make sure you hold the private key for one of these: "+strings.Join(ways, ", "))
	}
	if w.password == "no" {
		for _, s := range r.Settings {
			if s.Name == "kbdinteractiveauthentication" && s.Value == "yes" {
				p.Warnings = append(p.Warnings, "keyboard-interactive login is on, so with PAM a password can still be typed")
			}
		}
	}
	if w.port != 0 {
		if why := sshPortChecks(ctx, e, pl, w, cfg, r); why != "" {
			return refuse("%s", why)
		}
	}
	pl.content = w.content()
	pl.reload = sshReload(e, r)
	if pl.reload == nil {
		return refuse("there is no way to make sshd read the new configuration without stopping it (no systemd, and no pid file)")
	}
	p.Before = fmt.Sprintf("sshd: password login %s, root login %s, port %s", sshVal(r, "passwordauthentication"), sshVal(r, "permitrootlogin"), sshVal(r, "port"))
	p.After = strings.TrimSpace(strings.ReplaceAll(strings.TrimPrefix(pl.content, sshMark+"\n"), "\n", "; "))
	p.Steps = append(p.Steps, "write "+sshDropIn)
	for _, c := range pl.fwCmds {
		p.Steps = append(p.Steps, strings.Join(c.do, " "))
	}
	for _, c := range pl.label {
		p.Steps = append(p.Steps, strings.Join(c.do, " "))
	}
	p.Steps = append(p.Steps, "sshd -t", strings.Join(pl.reload, " "), "open sessions stay connected")
	return pl
}

func sshVal(r *pb.GetSSHResponse, name string) string {
	for _, s := range r.Settings {
		if s.Name == name {
			return s.Value
		}
	}
	return "?"
}

func sshEffectiveOf(ctx context.Context, e sysEnv, bin string) map[string][]string {
	out, err := fwRun(ctx, e, bin, "-T")
	if err != nil {
		return nil
	}
	return sshEffective(out)
}

// sshPortChecks checks a port change and works out what has to be opened for it: the node's firewall and, where
// SELinux is on, the port label.
func sshPortChecks(ctx context.Context, e sysEnv, pl *sshPlanned, w sshWanted, cfg *sshConfig, r *pb.GetSSHResponse) string {
	p := pl.plan
	if r.SocketActivated {
		return "the SSH port belongs to ssh.socket (systemd), so changing Port in the configuration does nothing and changing the socket restarts it in a way that can end sessions. That is not done from here yet"
	}
	for _, port := range r.Ports {
		if int(port) == w.port {
			return fmt.Sprintf("sshd already listens on port %d", w.port)
		}
	}
	if !e.has("ss") {
		return "ss (iproute2) is not installed, so whether the port is free cannot be checked"
	}
	out, err := fwRun(ctx, e, "ss", "-H", "-tulnp")
	if err != nil {
		return "what the node listens on could not be read, so whether the port is free cannot be checked"
	}
	for _, l := range parseListening(out) {
		if int(l.Port) == w.port && l.Protocol == "tcp" {
			return fmt.Sprintf("port %d is already used by %s", w.port, firstNonEmpty(l.Process, "another program"))
		}
	}
	// Port lines add up: a Port line in the main file stays in force, so the node ends up on both. With none,
	// the default (22) is only used when no Port is given at all, so the new port replaces it.
	explicit := false
	for _, l := range cfg.lines {
		if l.key == "port" && !l.inMatch && l.file != sshDropIn {
			explicit = true
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s:%d also sets Port %s, and Port lines add up, so sshd will listen on both until that line is removed by hand (this page does not edit it)", l.file, l.line, l.val))
			break
		}
	}
	if !explicit {
		p.Warnings = append(p.Warnings, "sshd will stop listening on its old port: everything that connects to it (scripts, other machines' configuration) has to use the new one")
	}
	p.Warnings = append(p.Warnings, "the old port's firewall rule is left in place")
	// The firewall: the new port has to be reachable before sshd is told to use it.
	fw := collectFirewall(ctx, e)
	for _, f := range fw.Families {
		if f.State == stUnknown {
			return "the firewall could not be read completely, so whether the new port would be reachable cannot be checked"
		}
	}
	open4 := reachability(fw, famV4, "tcp", w.port).any
	open6 := reachability(fw, famV6, "tcp", w.port).any || !ipv6Matters(ctx)
	if !(open4 && open6) {
		switch fw.Backend {
		case backendUFW, backendFirewalld, backendNftables:
			fww := fwWanted{action: "allow", backend: fw.Backend, proto: "tcp", ports: portRange{w.port, w.port}}
			if fw.Backend == backendUFW {
				if o, err := fwRun(ctx, e, "ufw", "show", "added"); err == nil {
					fww.ufwAdded, fww.ufwTotal = parseUFWAdded(o)
				} else {
					return "ufw's rules could not be listed, so the new port cannot be opened first"
				}
			}
			cmds, err := fwCommands(ctx, e, fww, fw, keepSet{}, "pi-agent:ssh")
			if err != nil {
				return fmt.Sprintf("the new port cannot be opened in %s (%s), so sshd is not moved to it", fw.Backend, err)
			}
			pl.fwW, pl.fwCmds = fww, cmds
			p.Warnings = append(p.Warnings, fmt.Sprintf("port %d is opened in %s for everyone first", w.port, fw.Backend))
		default:
			return fmt.Sprintf("the node's firewall (%s) is not one this page can change, and it would block port %d. Open the port yourself first", fw.Backend, w.port)
		}
	}
	// SELinux: sshd may only bind a port labelled ssh_port_t.
	if _, err := os.Stat(e.fs.path("/sys/fs/selinux/enforce")); err == nil {
		if !e.has("semanage") {
			return "SELinux is on and semanage is not installed, so the port cannot be labelled for sshd"
		}
		o, err := fwRun(ctx, e, "semanage", "port", "-l")
		if err != nil {
			return "SELinux's port labels could not be read, so the port cannot be labelled for sshd"
		}
		have, other := sshPortLabel(string(o), w.port)
		switch {
		case have:
		case other != "":
			return fmt.Sprintf("SELinux labels port %d as %s, so sshd may not use it", w.port, other)
		default:
			port := strconv.Itoa(w.port)
			pl.label = []fwCmd{{"label the port", []string{"semanage", "port", "-a", "-t", "ssh_port_t", "-p", "tcp", port},
				[]string{"sh", "-c", "semanage port -d -t ssh_port_t -p tcp " + port + " 2>/dev/null; true"}}}
			p.Warnings = append(p.Warnings, fmt.Sprintf("SELinux is on: port %d is labelled ssh_port_t first", w.port))
		}
	}
	return ""
}

var semanageLine = regexp.MustCompile(`^(\S+)\s+tcp\s+(.*)$`)

// sshPortLabel reads "semanage port -l": whether the port is ssh_port_t, or the other type that holds it.
func sshPortLabel(out string, port int) (have bool, other string) {
	for _, l := range strings.Split(out, "\n") {
		m := semanageLine.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		for _, item := range strings.Split(m[2], ",") {
			item = strings.TrimSpace(item)
			lo, hi := item, item
			if a, b, ok := strings.Cut(item, "-"); ok {
				lo, hi = a, b
			}
			l, e1 := strconv.Atoi(lo)
			h, e2 := strconv.Atoi(hi)
			if e1 == nil && e2 == nil && l <= port && port <= h {
				if m[1] == "ssh_port_t" {
					return true, ""
				}
				other = m[1]
			}
		}
	}
	return false, other
}

// sshReload makes sshd read its configuration without ending sessions: systemd's reload, or SIGHUP to the
// pid in the pid file where there is no systemd.
func sshReload(e sysEnv, r *pb.GetSSHResponse) []string {
	if r.Service != "" && r.ServiceState == "active" && e.has("systemctl") {
		return []string{"systemctl", "reload", r.Service}
	}
	for _, pidFile := range []string{"/run/sshd.pid", "/var/run/sshd.pid"} {
		if _, err := os.Stat(e.fs.path(pidFile)); err == nil {
			return []string{"sh", "-c", "kill -HUP \"$(cat " + pidFile + ")\""}
		}
	}
	return nil
}

func (sshChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanSSH(c)
	if err != nil {
		return err
	}
	pl := planSSH(ctx, e, w)
	if pl.plan.Refused != "" {
		return fmt.Errorf("%s", pl.plan.Refused)
	}
	// The reload that puts the old configuration back is recorded first, so it runs last.
	s.record(pl.reload)
	if len(pl.fwCmds) > 0 {
		if err := runFirewallCmds(ctx, s, pl.fwW, pl.fwCmds); err != nil {
			return err
		}
	}
	for _, cmd := range pl.label {
		s.record(cmd.undo)
		if out, err := s.e.run(ctx, cmd.do[0], cmd.do[1:]...); err != nil {
			return fmt.Errorf("%s: %w %s", strings.Join(cmd.do, " "), err, firstLine(string(out), nil))
		}
	}
	if err := s.writeFile(sshDropIn, []byte(pl.content), 0o644); err != nil {
		return err
	}
	// Never reload a configuration sshd does not accept.
	if out, err := s.e.run(ctx, pl.bin, "-t"); err != nil {
		return fmt.Errorf("sshd does not accept the new configuration, so it was not loaded: %s", firstLine(string(out), nil))
	}
	if out, err := s.e.run(ctx, pl.reload[0], pl.reload[1:]...); err != nil {
		return fmt.Errorf("%s: %w %s", strings.Join(pl.reload, " "), err, firstLine(string(out), nil))
	}
	return nil
}

// sshBannerCheck connects to the port and reads sshd's greeting. It is a variable so tests can stand in.
var sshBannerCheck = func(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4)
	if _, err := conn.Read(buf); err != nil || string(buf) != "SSH-" {
		return fmt.Errorf("%s does not greet like an SSH server", addr)
	}
	return nil
}

func (sshChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanSSH(c)
	if err != nil {
		return err
	}
	bin := sshdBinary(e)
	if out, err := fwRun(ctx, e, bin, "-t"); err != nil {
		return fmt.Errorf("sshd does not accept its configuration: %s", firstLine(string(out), nil))
	}
	var r *pb.GetSSHResponse
	for i := 0; i < 20; i++ { // sshd binds the new port a moment after the reload
		r = collectSSH(ctx, e)
		if w.port == 0 || containsPort(r.Ports, w.port) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !r.SettingsKnown {
		return fmt.Errorf("sshd would not say what it does afterwards")
	}
	for _, k := range []struct{ name, want string }{{"passwordauthentication", w.password}, {"permitrootlogin", w.rootLogin}} {
		if k.want == "" {
			continue
		}
		got := sshVal(r, k.name)
		if k.name == "permitrootlogin" && got == "without-password" {
			got = "prohibit-password"
		}
		if got != k.want {
			return fmt.Errorf("sshd still has %s %s (something read earlier sets it)", k.name, got)
		}
	}
	if w.port != 0 {
		if !containsPort(r.Ports, w.port) {
			return fmt.Errorf("sshd is not listening on port %d", w.port)
		}
		if err := sshBannerCheck(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(w.port))); err != nil {
			return err
		}
	}
	if w.password == "no" || w.rootLogin == "no" {
		if len(sshWayIn(r, "", w.rootLogin != "no")) == 0 {
			return fmt.Errorf("nobody who can use sudo would be able to log in by key afterwards")
		}
	}
	return nil
}

func containsPort(ports []int32, p int) bool {
	for _, x := range ports {
		if int(x) == p {
			return true
		}
	}
	return false
}

var _ = sort.Strings
