package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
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
	sshCloseOld   = "close_old_ports"
	sshMark       = "# Managed by Pi Controller. Change it from the node's page; a copy of a hand edit is kept when it is replaced."
)

type sshWanted struct {
	action              string
	password, rootLogin string
	port                int
	closeOld            bool   // keep only port, and stop listening on the others this page left open
	user, key           string // add_key and remove_key
	fingerprint         string // remove_key
}

func cleanSSH(c *pb.SystemChange) (sshWanted, error) {
	var w sshWanted
	w.action = strings.TrimSpace(c.GetSshAction())
	switch w.action {
	case "set":
	case sshCloseOld:
		w.closeOld = true
	case sshKeyAdd, sshKeyRemove:
		w.user, w.key, w.fingerprint = strings.TrimSpace(c.GetSshUser()), strings.TrimSpace(c.GetSshKey()), strings.TrimSpace(c.GetSshFingerprint())
		if !sshUserName.MatchString(w.user) {
			return w, status.Errorf(codes.InvalidArgument, "give the account's user name")
		}
		if w.action == sshKeyAdd {
			if _, _, err := parseNewKey(w.key); err != nil {
				return w, err
			}
		} else if !fingerprintRe.MatchString(w.fingerprint) {
			return w, status.Errorf(codes.InvalidArgument, "give the key's fingerprint, as SHA256:...")
		}
		return w, nil
	default:
		return w, status.Errorf(codes.InvalidArgument, "the SSH action must be set, close_old_ports, add_key or remove_key")
	}
	switch v := strings.TrimSpace(c.GetSshPasswordAuth()); v {
	case "":
	case "yes":
		w.password = "yes" // a constant, so nothing taken from the request reaches the file as it came
	case "no":
		w.password = "no"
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
	if w.closeOld && (w.port == 0 || w.password != "" || w.rootLogin != "") {
		return w, status.Errorf(codes.InvalidArgument, "closing the old port needs the port to keep, and nothing else")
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
	managed  sshManaged
	undo     []string
}

// sshManaged is what this page's drop-in holds.
type sshManaged struct {
	password, root string
	ports          []int
}

// readManaged reads the drop-in this page made earlier, so a later change keeps what an earlier one set.
func readManaged(e sysEnv) sshManaged {
	var m sshManaged
	b, err := os.ReadFile(e.fs.path(sshDropIn))
	if err != nil || !strings.Contains(string(b), sshMark) {
		return m
	}
	for _, l := range lines(b) {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		switch strings.ToLower(f[0]) {
		case "passwordauthentication":
			switch f[1] {
			case "yes":
				m.password = "yes"
			case "no":
				m.password = "no"
			}
		case "permitrootlogin":
			m.root = f[1]
		case "port":
			if n, err := strconv.Atoi(f[1]); err == nil && n > 0 && n < 65536 {
				m.ports = append(m.ports, n)
			}
		}
	}
	return m
}

func (m sshManaged) content() string {
	var b strings.Builder
	b.WriteString(sshMark + "\n")
	if m.password != "" {
		b.WriteString("PasswordAuthentication " + m.password + "\n")
	}
	if m.root != "" {
		b.WriteString("PermitRootLogin " + m.root + "\n")
	}
	for _, p := range m.ports {
		b.WriteString("Port " + strconv.Itoa(p) + "\n")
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
	if w.closeOld {
		parts = []string{"stop listening on the old SSH port, keep " + strconv.Itoa(w.port)}
	} else if w.port != 0 {
		parts = append(parts, "SSH port "+strconv.Itoa(w.port)+" (the old one stays open until closed separately)")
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
	if isKeyAction(w.action) {
		return planKeys(ctx, e, w).plan, nil
	}
	return planSSH(ctx, e, w).plan, nil
}

// sshWayIn lists who could still log in once the change is made: an account sshd lets in by key, that is not
// locked or expired, with a key that has no options (a forced command or an address limit does not give a
// person a shell), and the right to use sudo without a password they do not have (NOPASSWD in sudoers, or a
// usable password; root counts when root may log in by key). What could not be told does not count.
func sshWayIn(r *pb.GetSSHResponse, rootLogin string, includeRoot bool) []string {
	ways, _ := sshWayInWhy(r, rootLogin, includeRoot)
	return ways
}

// sshWayInWhy also says why accounts that can use sudo were not counted.
func sshWayInWhy(r *pb.GetSSHResponse, rootLogin string, includeRoot bool) (ways, why []string) {
	for _, u := range r.Users {
		skip := func(reason string) { why = append(why, u.Name+": "+reason) }
		if !u.Sudo && u.Name != "root" {
			continue
		}
		switch {
		case !u.Answered:
			skip("sshd would not say what it does for it")
			continue
		case !u.Allowed:
			skip("sshd does not let it in")
			continue
		case u.AddressDependent:
			skip("sshd treats it differently by address")
			continue
		case u.PubkeyAuth != "yes":
			skip("key login is off for it")
			continue
		case u.AccountState != "ok":
			skip("the account is " + strings.ReplaceAll(firstNonEmpty(u.AccountState, "unknown"), "_", " "))
			continue
		}
		var good *pb.SSHKey
		var opts []string
		for _, k := range u.Keys {
			if k.Restrictions == "" {
				good = k
				break
			}
			opts = append(opts, k.Restrictions)
		}
		unsafe := false
		for _, w := range u.Warnings {
			for _, sub := range []string{"written by others", "belongs to someone else", "symbolic link", "not a regular file", "network or FUSE", "in time", "would not say"} {
				unsafe = unsafe || strings.Contains(w, sub)
			}
		}
		switch {
		case good == nil && len(opts) > 0:
			skip("its keys have options (" + clip(strings.Join(opts, "; "), 80) + ")")
			continue
		case good == nil:
			skip("it has no key")
			continue
		case unsafe:
			skip("sshd would not accept its key files")
			continue
		}
		basis := u.SudoBasis
		if u.Name == "root" {
			rl := rootLogin
			if rl == "" {
				rl = u.RootLogin
			}
			if !includeRoot || rl == "no" || rl == "" {
				skip("root login is off")
				continue
			}
			basis = "root"
		} else if basis != "nopasswd" && basis != "password" {
			skip("sudo would ask for a password it does not have, or sudoers could not be read")
			continue
		}
		ways = append(ways, fmt.Sprintf("%s (%s, sudo: %s)", u.Name, good.Fingerprint, map[string]string{"nopasswd": "NOPASSWD in sudoers", "password": "its password", "root": "it is root"}[basis]))
	}
	return ways, why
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
	am := sshSettingOf(r, "authenticationmethods")
	if w.password == "no" || w.rootLogin == "no" {
		if am == "" {
			return refuse("sshd did not say which AuthenticationMethods it requires, so whether a key is enough to log in cannot be checked")
		}
		if am != "any" && (strings.Contains(am, "password") || strings.Contains(am, "keyboard-interactive")) {
			return refuse("sshd requires %q to log in, which this page cannot judge, so passwords are not turned off or root login closed from here", am)
		}
		if len(r.OtherLoginSources) > 0 {
			p.Warnings = append(p.Warnings, "keys or certificates may also come from "+strings.Join(r.OtherLoginSources, "; ")+"; only the keys listed on the page are counted as a way in")
		}
		ways, why := sshWayInWhy(r, w.rootLogin, w.rootLogin != "no")
		if len(ways) == 0 {
			return refuse("no account can be counted on to log in by key and use sudo, so %s could leave nobody able to log in. Add a key for such an account first. Not counted: %s", map[bool]string{true: "turning passwords off", false: "closing root login"}[w.password == "no"], strings.Join(why, "; "))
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
	m := readManaged(e)
	if w.password != "" {
		m.password = w.password
	}
	if w.rootLogin != "" {
		m.root = w.rootLogin
	}
	explicit := map[int]bool{} // ports the person's own files set: they are never touched
	for _, l := range cfg.lines {
		if l.key == "port" && !l.inMatch && l.file != sshDropIn {
			if n, err := strconv.Atoi(l.val); err == nil {
				explicit[n] = true
			}
		}
	}
	switch {
	case w.closeOld:
		if !containsPort(r.Ports, w.port) {
			return refuse("sshd is not listening on port %d, so it cannot be the one kept", w.port)
		}
		for _, l := range cfg.lines {
			if l.key == "port" && !l.inMatch && l.file != sshDropIn && l.val != strconv.Itoa(w.port) {
				return refuse("%s:%d sets Port %s, and this page does not edit your own configuration, so it cannot close that port. Remove the line yourself", l.file, l.line, l.val)
			}
		}
		if len(r.Ports) <= 1 {
			return refuse("sshd listens on one port only, so there is no old port to close")
		}
		// Nobody has shown that the kept port works from outside unless the firewall lets it in and a session
		// (if any are open) came in on it.
		if why := sshPortReachable(ctx, e, w.port); why != "" {
			return refuse("%s", why)
		}
		if !r.SessionsKnown {
			return refuse("the open SSH sessions could not be listed, so whether anyone has logged in on port %d cannot be checked", w.port)
		}
		if len(r.SessionPorts) > 0 && !containsPort(r.SessionPorts, w.port) {
			return refuse("every open SSH session is on a port that would be closed, so nobody has shown that port %d works. Log in on port %d from a new connection first, then try again", w.port, w.port)
		}
		m.ports = []int{w.port}
		p.Warnings = append(p.Warnings, fmt.Sprintf("new connections to the other port(s) %s stop at once; log in on port %d from a new connection first, and update anything that still uses the old one", sshPortList(r.Ports, w.port), w.port))
		if r.Sessions > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%d session(s) are open; they stay connected", r.Sessions))
		}
	case w.port != 0:
		if why := sshPortChecks(ctx, e, pl, w, cfg, r); why != "" {
			return refuse("%s", why)
		}
		if len(m.ports) == 0 {
			for _, n := range r.Ports { // what sshd listens on now, other than the ports the person's files set
				if !explicit[int(n)] {
					m.ports = append(m.ports, int(n))
				}
			}
		}
		m.ports = append(m.ports, w.port)
		p.Warnings = append(p.Warnings, fmt.Sprintf("sshd keeps listening on the old port too. Once you have logged in on port %d from a new connection, close the old one as its own change.", w.port))
	}
	pl.content = m.content()
	pl.managed = m
	pl.reload, pl.undo = sshReload(e, r, pl.bin)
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

func sshSettingOf(r *pb.GetSSHResponse, name string) string {
	for _, s := range r.Settings {
		if s.Name == name {
			return s.Value
		}
	}
	return ""
}

func sshVal(r *pb.GetSSHResponse, name string) string {
	for _, s := range r.Settings {
		if s.Name == name {
			return s.Value
		}
	}
	return "?"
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
	// Port lines add up: a Port line in the person's files stays in force next to ours.
	for _, l := range cfg.lines {
		if l.key == "port" && !l.inMatch && l.file != sshDropIn {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s:%d also sets Port %s, and Port lines add up, so sshd will listen on both until that line is removed by hand (this page does not edit it)", l.file, l.line, l.val))
			break
		}
	}
	p.Warnings = append(p.Warnings, "the old port's firewall rule is left in place")
	// Ports the node itself needs are refused even when nothing listens on them at this moment (K3s stopped, say).
	for _, rp := range sshReserved {
		if w.port >= rp.lo && w.port <= rp.hi {
			return fmt.Sprintf("port %d is used by %s, so sshd is not moved to it", w.port, rp.what)
		}
	}
	if lp := localPort(ctx); lp > 0 && lp == w.port {
		return fmt.Sprintf("port %d is the one this agent answers on, so sshd is not moved to it", w.port)
	}
	ks := buildKeepSet(ctx, e)
	if ks.why != "" {
		return "what the node needs reachable could not be worked out (" + ks.why + "), so the port cannot be checked"
	}
	if hit := ks.touching("tcp", portRange{w.port, w.port}); len(hit) > 0 {
		return fmt.Sprintf("port %d is in use by %s", w.port, hit[0].String())
	}
	// The firewall: the new port has to be reachable before sshd is told to use it.
	fw := collectFirewall(ctx, e)
	if why := sshFirewallUnknown(fw, w.port); why != "" {
		return why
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

var sshUnitName = regexp.MustCompile(`^[A-Za-z0-9@._-]+$`)

// sshReload makes sshd read its configuration without ending sessions: systemd's reload, or SIGHUP to the
// pid in the pid file where there is no systemd. The second answer is what a roll back runs: the same, and
// when that fails because sshd is not running, it starts sshd.
func sshReload(e sysEnv, r *pb.GetSSHResponse, bin string) (reload, undo []string) {
	if r.Service != "" && sshUnitName.MatchString(r.Service) && r.ServiceState == "active" && e.has("systemctl") {
		return []string{"systemctl", "reload", r.Service}, []string{"sh", "-c", "systemctl reload " + r.Service + " || systemctl start " + r.Service}
	}
	for _, pidFile := range []string{"/run/sshd.pid", "/var/run/sshd.pid"} {
		if _, err := os.Stat(e.fs.path(pidFile)); err == nil {
			hup := "kill -HUP \"$(cat " + pidFile + ")\""
			return []string{"sh", "-c", hup}, []string{"sh", "-c", "{ " + hup + " || \"$(command -v sshd || echo /usr/sbin/sshd)\"; } >/dev/null 2>&1 </dev/null"}
		}
	}
	return nil, nil
}

func sshPortList(ports []int32, keep int) string {
	var out []string
	for _, p := range ports {
		if int(p) != keep {
			out = append(out, strconv.Itoa(int(p)))
		}
	}
	return strings.Join(out, ", ")
}

func (sshChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanSSH(c)
	if err != nil {
		return err
	}
	if isKeyAction(w.action) {
		kp := planKeys(ctx, e, w)
		if kp.plan.Refused != "" {
			return fmt.Errorf("%s", kp.plan.Refused)
		}
		return kp.apply(e, s)
	}
	pl := planSSH(ctx, e, w)
	if pl.plan.Refused != "" {
		return fmt.Errorf("%s", pl.plan.Refused)
	}
	// The reload that puts the old configuration back is recorded first, so it runs last.
	s.record(pl.undo)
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
	if isKeyAction(w.action) {
		fp := w.fingerprint
		if w.action == sshKeyAdd {
			pub, _, _ := parseNewKey(w.key)
			fp = ssh.FingerprintSHA256(pub)
		}
		return verifyKeys(ctx, e, w, fp)
	}
	bin := sshdBinary(e)
	if out, err := fwRun(ctx, e, bin, "-t"); err != nil {
		return fmt.Errorf("sshd does not accept its configuration: %s", firstLine(string(out), nil))
	}
	m := readManaged(e)
	var r *pb.GetSSHResponse
	for i := 0; i < 20; i++ { // sshd binds the new port a moment after the reload
		r = collectSSH(ctx, e)
		ok := true
		for _, port := range m.ports {
			ok = ok && containsPort(r.Ports, port)
		}
		if w.closeOld && len(r.Ports) > len(m.ports) {
			ok = false // the old port closes a moment after the reload
		}
		if ok {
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
	if len(m.ports) > 0 {
		allowed := map[int]bool{}
		for _, port := range m.ports {
			allowed[port] = true
		}
		for _, l := range readSSHConfig(e).lines {
			if n, err := strconv.Atoi(l.val); l.key == "port" && !l.inMatch && l.file != sshDropIn && err == nil {
				allowed[n] = true
			}
		}
		for _, port := range r.Ports {
			if !allowed[int(port)] {
				return fmt.Errorf("sshd still listens on port %d", port)
			}
		}
		for _, port := range m.ports {
			if !containsPort(r.Ports, port) {
				return fmt.Errorf("sshd is not listening on port %d", port)
			}
			if err := sshBannerCheck(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err != nil {
				return err
			}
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

type sshReservedPort struct {
	lo, hi int
	what   string
}

// sshReserved are the ports K3s, the controller and this agent use, kept off limits whether or not they are bound.
var sshReserved = []sshReservedPort{
	{6443, 6443, "the K3s API"}, {10250, 10250, "the K3s kubelet"}, {10257, 10259, "K3s"}, {2379, 2380, "the K3s datastore (etcd)"},
	{9091, 9091, "this agent"}, {8080, 8080, "the controller"}, {53, 53, "DNS"}, {5001, 5001, "the K3s registry"}, {9345, 9345, "K3s"},
}

func sshFirewallUnknown(fw *pb.GetFirewallResponse, port int) string {
	for _, f := range fw.Families {
		if f.State == stUnknown {
			return fmt.Sprintf("the firewall could not be read completely, so whether port %d is reachable cannot be checked", port)
		}
	}
	return ""
}

// sshPortReachable refuses (with a reason) unless the node's firewall lets the port in over IPv4 and IPv6.
func sshPortReachable(ctx context.Context, e sysEnv, port int) string {
	fw := collectFirewall(ctx, e)
	if why := sshFirewallUnknown(fw, port); why != "" {
		return why
	}
	if !reachability(fw, famV4, "tcp", port).any || !(reachability(fw, famV6, "tcp", port).any || !ipv6Matters(ctx)) {
		return fmt.Sprintf("the node's firewall does not let port %d in, so closing the other port could lock everyone out. Open it first", port)
	}
	return ""
}
