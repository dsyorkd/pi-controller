package agent

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The node's security posture, read only. It says what is set up and what looks risky, and says "could not tell"
// where it could not read something. It never returns a password, a hash or a key.

const (
	maxSecuritySudoRules = 100
	maxSecurityAccounts  = 200
	maxSecurityJails     = 20
	securityLogWindow    = "24 hours"
	maxSecurityLogBytes  = 2 << 20
)

func collectSecurity(ctx context.Context, e sysEnv) *pb.GetSecurityResponse {
	r := &pb.GetSecurityResponse{}
	r.AutoUpdates = securityAutoUpdates(ctx, e)
	r.Fail2Ban = securityFail2ban(ctx, e)
	r.Mac = securityMAC(e)
	r.Logins = securityLogins(ctx, e)
	sd := readSudoers(e)
	securitySudo(sd, r)
	securityAccounts(e, sd, r)
	securityWarnings(e, sd, r)
	return r
}

// unitEnabled says whether systemd would start a unit by itself; known is false when it could not be asked.
func unitEnabled(ctx context.Context, e sysEnv, units ...string) (enabled, known bool) {
	if !e.has("systemctl") {
		return false, false
	}
	for _, u := range units {
		out, err := fwRun(ctx, e, "systemctl", "is-enabled", u)
		switch strings.TrimSpace(string(out)) {
		case "enabled", "enabled-runtime", "static", "alias":
			return true, true
		case "disabled", "masked", "not-found", "indirect", "linked":
			known = true
		default:
			if err == nil {
				known = true
			}
		}
	}
	return false, known
}

func fileHas(e sysEnv, path string, re *regexp.Regexp) (found, readable bool) {
	b, err := os.ReadFile(e.fs.path(path))
	if err != nil {
		return false, os.IsNotExist(err)
	}
	return re.Match(b), true
}

var (
	reAptDumpUnattended = regexp.MustCompile(`^APT::Periodic::Unattended-Upgrade\s+"([^"]*)"\s*;`)
	reAptDumpOrigin     = regexp.MustCompile(`^Unattended-Upgrade::(?:Allowed-Origins|Origins-Pattern)::?\s+"([^"]*)"\s*;`)
	reDnfUpgrade        = regexp.MustCompile(`(?m)^\s*upgrade_type\s*=\s*(\w+)`)
)

// aptSettings asks apt itself what it will do. apt-config dump prints the merged result of every file apt reads
// (apt.conf, apt.conf.d with its own skip rules, comments, nested forms), so the last setting wins exactly as it does
// when the daily job runs. known is false when apt-config is missing or fails: the caller reports "could not tell".
func aptSettings(ctx context.Context, e sysEnv) (on, known bool, origins []string) {
	if !e.has("apt-config") {
		return false, false, nil
	}
	out, err := fwRun(ctx, e, "apt-config", "dump")
	if err != nil || !bytes.Contains(out, []byte("APT::")) {
		return false, false, nil
	}
	for _, line := range strings.Split(string(out), "\n") {
		if m := reAptDumpUnattended.FindStringSubmatch(line); m != nil {
			on = strings.TrimSpace(m[1]) != "0" && strings.TrimSpace(m[1]) != ""
		}
		if m := reAptDumpOrigin.FindStringSubmatch(line); m != nil && len(origins) < 20 {
			origins = append(origins, clip(m[1], 120))
		}
	}
	return on, true, origins
}

// dnfApplies reports whether /etc/dnf/automatic.conf lets the plain dnf-automatic timer install updates.
func dnfApplies(e sysEnv) bool {
	conf, _ := os.ReadFile(e.fs.path("/etc/dnf/automatic.conf"))
	return regexp.MustCompile(`(?m)^\s*apply_updates\s*=\s*(yes|true|1|on)`).Match(conf)
}

func securityAutoUpdates(ctx context.Context, e sysEnv) *pb.SecurityAutoUpdates {
	a := &pb.SecurityAutoUpdates{Tool: "none"}
	exists := func(p string) bool { _, err := os.Stat(e.fs.path(p)); return err == nil }
	switch {
	case exists("/usr/bin/unattended-upgrade") || exists("/etc/apt/apt.conf.d/50unattended-upgrades"):
		a.Tool, a.Installed = "unattended-upgrades", true
		on, readable, origins := aptSettings(ctx, e)
		timer, tknown := unitEnabled(ctx, e, "apt-daily-upgrade.timer")
		a.Known = readable && tknown
		a.Enabled = on && timer
		a.Origins = origins
		a.Installs = "listed"
		if readable && len(origins) > 0 {
			a.Installs = "security"
			for _, o := range origins {
				if !strings.Contains(strings.ToLower(o), "security") {
					a.Installs = "listed"
				}
			}
		} else if readable {
			a.Installs = "unknown"
		}
		switch {
		case !readable:
			a.Detail = "apt did not say whether it is switched on (apt-config dump failed)"
		case !tknown:
			a.Detail = "could not read whether the apt-daily-upgrade timer is enabled"
		case !on:
			a.Detail = "installed, but apt does not have APT::Periodic::Unattended-Upgrade set to 1"
		case !timer:
			a.Detail = "set to 1, but the apt-daily-upgrade timer is not enabled"
		default:
			a.Detail = "runs from the apt-daily-upgrade timer"
		}
	case exists("/usr/bin/dnf-automatic") || exists("/etc/dnf/automatic.conf"):
		a.Tool, a.Installed = "dnf-automatic", true
		// Only the timers that install count: "notifyonly" and "download" never apply an update.
		inst, known := unitEnabled(ctx, e, "dnf-automatic-install.timer")
		plain, k2 := unitEnabled(ctx, e, "dnf-automatic.timer")
		a.Known = known || k2
		conf, cerr := os.ReadFile(e.fs.path("/etc/dnf/automatic.conf"))
		a.Enabled = inst || (plain && dnfApplies(e))
		a.Installs = "unknown"
		if cerr == nil {
			a.Installs = "all" // dnf-automatic's default upgrade_type is "default": every update
		}
		if m := reDnfUpgrade.FindSubmatch(conf); m != nil {
			a.Detail = "upgrade_type = " + clip(string(m[1]), 20)
			switch string(m[1]) {
			case "security":
				a.Installs = "security"
			case "default":
				a.Installs = "all"
			default:
				a.Installs = "unknown"
			}
		}
		if !a.Enabled && a.Known {
			a.Detail = strings.TrimSpace("no timer that installs updates is enabled. " + a.Detail)
		}
	case exists("/etc/yum/yum-cron.conf"):
		a.Tool, a.Installed = "yum-cron", true
		a.Enabled, a.Known = unitEnabled(ctx, e, "yum-cron.service")
	default:
		a.Known = e.has("systemctl") || exists("/etc/os-release")
		a.Detail = "no automatic update tool was found"
	}
	return a
}

var reJailList = regexp.MustCompile(`(?m)Jail list:\s*(.*)$`)
var reJailName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)

func securityFail2ban(ctx context.Context, e sysEnv) *pb.SecurityFail2Ban {
	f := &pb.SecurityFail2Ban{Installed: e.has("fail2ban-client")}
	if !f.Installed {
		f.Known = true
		for _, other := range []string{"sshguard", "crowdsec"} {
			if e.has(other) || e.has(other+"-agent") {
				f.OtherTool = other
			}
		}
		return f
	}
	out, err := fwRun(ctx, e, "systemctl", "is-active", "fail2ban")
	f.Active = strings.TrimSpace(string(out)) == "active"
	if err != nil && !f.Active && !e.has("systemctl") {
		f.Detail = "could not tell whether it runs"
		return f
	}
	f.Known = true
	if !f.Active {
		f.Detail = "installed but not running"
		return f
	}
	st, err := fwRun(ctx, e, "fail2ban-client", "status")
	if err != nil {
		f.Known = false
		f.Detail = "fail2ban-client did not answer (it needs root)"
		return f
	}
	m := reJailList.FindStringSubmatch(string(st))
	if m == nil {
		return f
	}
	for _, name := range strings.Split(m[1], ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if len(f.Jails) >= maxSecurityJails {
			f.Detail = "more jails than are listed here"
			break
		}
		if !reJailName.MatchString(name) {
			continue
		}
		j := &pb.SecurityJail{Name: name}
		if js, err := fwRun(ctx, e, "fail2ban-client", "status", name); err == nil {
			j.CurrentlyBanned = toInt32(jailNum(string(js), "Currently banned"))
			j.TotalBanned = toInt32(jailNum(string(js), "Total banned"))
			j.CurrentlyFailed = toInt32(jailNum(string(js), "Currently failed"))
			if m := reBannedList.FindStringSubmatch(string(js)); m != nil {
				for _, f := range strings.Fields(m[1]) {
					if len(j.BannedIps) >= maxBannedIPs {
						j.BannedTruncated = true
						break
					}
					if a, err := netip.ParseAddr(f); err == nil {
						j.BannedIps = append(j.BannedIps, a.Unmap().String())
					}
				}
			}
		}
		f2bJailSettings(ctx, e, j)
		f.Jails = append(f.Jails, j)
	}
	return f
}

func jailNum(out, label string) int {
	for _, l := range strings.Split(out, "\n") {
		if i := strings.Index(l, label+":"); i >= 0 {
			n, err := strconv.Atoi(strings.TrimSpace(l[i+len(label)+1:]))
			if err == nil && n >= 0 {
				return n
			}
		}
	}
	return 0
}

func securityMAC(e sysEnv) *pb.SecurityMAC {
	m := &pb.SecurityMAC{System: "none", Known: true}
	if b, err := os.ReadFile(e.fs.path("/sys/fs/selinux/enforce")); err == nil {
		m.System = "selinux"
		if strings.TrimSpace(string(b)) == "1" {
			m.Mode = "enforcing"
		} else {
			m.Mode = "permissive"
		}
		return m
	}
	if b, err := os.ReadFile(e.fs.path("/etc/selinux/config")); err == nil && regexp.MustCompile(`(?m)^SELINUX=(enforcing|permissive)`).Match(b) {
		m.System, m.Mode, m.Detail = "selinux", "disabled", "configured, but not loaded in the running kernel"
		return m
	}
	if b, err := os.ReadFile(e.fs.path("/sys/module/apparmor/parameters/enabled")); err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), "Y") {
		m.System, m.Mode = "apparmor", "enabled"
		pb, err := os.ReadFile(e.fs.path("/sys/kernel/security/apparmor/profiles"))
		if err != nil {
			m.Detail = "the profile list could not be read"
			return m
		}
		for _, l := range lines(pb) {
			switch {
			case strings.HasSuffix(l, "(enforce)"):
				m.ProfilesEnforce++
			case strings.HasSuffix(l, "(complain)"):
				m.ProfilesComplain++
			}
		}
		return m
	}
	m.Detail = "neither SELinux nor AppArmor is active"
	return m
}

// sshd's lines, anchored: a line is only counted when it starts with the log prefix (or is sshd's own bare format),
// so text inside a user name chosen by an attacker cannot pass for a second failed login.
const logPrefix = `(?:(?:\w{3} +\d+ [\d:]{8}|\d{4}-\d\d-\d\dT\S+) \S+ sshd(?:-session)?\[\d+\]: )`

var (
	reFailedPassword = regexp.MustCompile(`^(\S+) \S+ sshd(?:-session)?\[\d+\]: Failed (?:password|publickey|keyboard-interactive/pam) for (?:invalid user )?(\S+) from (\S+) port`)
	reInvalidUser    = regexp.MustCompile(`^(\S+) \S+ sshd(?:-session)?\[\d+\]: Invalid user (\S*) from (\S+)`)
	reLogFailed      = regexp.MustCompile(`^` + logPrefix + `?(?:Failed (?:password|publickey|keyboard-interactive/pam) for (?:invalid user )?(\S+) from (\S+) port|Invalid user (\S*) from (\S+))`)
)

func cleanLogName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return clip(b.String(), 40)
}

func securityLogins(ctx context.Context, e sysEnv) *pb.SecurityLogins {
	l := &pb.SecurityLogins{Window: securityLogWindow}
	type key struct{ user, src string }
	counts := map[key]*pb.SecurityFailedLogin{}
	add := func(user, src, when string) {
		if a, err := netip.ParseAddr(src); err != nil {
			src = "unknown"
		} else {
			src = a.WithZone("").String() // a zone suffix is text the sender chose
		}
		k := key{cleanLogName(user), src}
		f := counts[k]
		if f == nil {
			f = &pb.SecurityFailedLogin{User: k.user, Source: k.src}
			counts[k] = f
		}
		f.Count++
		f.Last = when
		l.Total++
	}
	if e.has("journalctl") {
		out, err := fwRun(ctx, e, "journalctl", "-t", "sshd", "--since", "-"+strings.ReplaceAll(securityLogWindow, " ", ""), "--no-pager", "-o", "short-iso", "-n", "5000")
		if err == nil {
			l.Known = true
			for _, line := range lines(out) {
				if m := reFailedPassword.FindStringSubmatch(line); m != nil {
					add(m[2], m[3], m[1])
				} else if m := reInvalidUser.FindStringSubmatch(line); m != nil {
					add(m[2], m[3], m[1])
				}
			}
		}
	}
	if !l.Known || l.Total == 0 {
		// A journal that holds nothing about sshd (a node that logs to files) does not mean nothing failed.
		for _, p := range []string{"/var/log/auth.log", "/var/log/secure"} {
			b, err := readTail(e.fs.path(p), maxSecurityLogBytes)
			if err != nil {
				continue
			}
			l.Known = true
			l.Window = "the log file as far back as it goes (last 2 MiB)"
			for _, line := range lines(b) {
				if m := reLogFailed.FindStringSubmatch(line); m != nil {
					if m[1] != "" {
						add(m[1], m[2], "")
					} else {
						add(m[3], m[4], "")
					}
				}
			}
			break
		}
	}
	if !l.Known {
		l.Detail = "no journal or auth log could be read"
		return l
	}
	for _, f := range counts {
		l.Top = append(l.Top, f)
	}
	sort.Slice(l.Top, func(i, j int) bool {
		if l.Top[i].Count != l.Top[j].Count {
			return l.Top[i].Count > l.Top[j].Count
		}
		return l.Top[i].User+l.Top[i].Source < l.Top[j].User+l.Top[j].Source
	})
	if len(l.Top) > 10 {
		l.Top = l.Top[:10]
	}
	return l
}

// readTail returns at most n bytes from the end of a regular file.
func readTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	off := fi.Size() - n
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err.Error() != "EOF" {
		return nil, err
	}
	return buf, nil
}

// securitySudo lists the rules read from sudoers. A partial reading is never presented as the whole answer: with
// aliases, includes that are not followed or unreadable files, sudo_known is false and sudo_detail says why.
func securitySudo(sd sudoersRead, r *pb.GetSecurityResponse) {
	r.SudoKnown = sd.complete()
	r.SudoDetail = sd.detail()
	for _, x := range sd.rules {
		if len(r.SudoRules) >= maxSecuritySudoRules {
			r.Truncated = true
			break
		}
		r.SudoRules = append(r.SudoRules, &pb.SecuritySudoRule{Who: clip(x.who, 60), RunAs: clip(x.runAs, 60), Commands: clip(x.commands, 160),
			Nopasswd: x.nopasswd, AllCommands: x.all && x.commands == "ALL", File: x.file, Line: toInt32(x.line)})
	}
}

func securityAccounts(e sysEnv, sd sudoersRead, r *pb.GetSecurityResponse) {
	b, err := os.ReadFile(e.fs.path("/etc/shadow"))
	if err != nil {
		return // accounts_known stays false: the passwords' state cannot be told
	}
	r.AccountsKnown = true
	today := time.Now().Unix() / 86400
	type sh struct {
		hash                     string
		lastchg, max, expire     int64
		hasHash, empty, lockMark bool
	}
	shadow := map[string]sh{}
	for _, l := range lines(b) {
		f := strings.Split(l, ":")
		if len(f) < 8 {
			continue
		}
		num := func(s string) int64 {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return -1
			}
			return n
		}
		s := sh{hash: f[1], lastchg: num(f[2]), max: num(f[4]), expire: num(f[7])}
		s.empty = f[1] == ""
		s.lockMark = strings.HasPrefix(f[1], "!") || strings.HasPrefix(f[1], "*")
		s.hasHash = !s.empty && !s.lockMark
		shadow[f[0]] = s
	}
	for _, u := range readPasswd(e) {
		login := loginShell(u.shell)
		s, found := shadow[u.name]
		if !login && u.uid != 0 && !(found && s.empty) {
			continue
		}
		if len(r.Accounts) >= maxSecurityAccounts {
			r.Truncated = true
			break
		}
		a := &pb.SecurityAccount{Name: clip(u.name, 40), Uid: u.uid, Shell: clip(u.shell, 60), CanLogin: login, State: "unknown"}
		groups := groupsOf(e, u)
		// A finding from a rule that was read stays shown even when the whole of sudoers could not be read (the
		// list is marked incomplete); only the lockout check ignores the rules then.
		a.Sudo = sudoGroup(groups) || u.name == "root"
		if !a.Sudo {
			a.Sudo, _ = sudoFullFor(e, sd.rules, u.name, groups)
		}
		if !a.Sudo && sudoLimitedFor(e, sd.rules, u.name, groups) {
			a.LimitedSudo = true
			a.Note = strings.TrimSpace(a.Note + " limited sudo, which may still allow full root access (rsync, editors, find, less and similar tools can start a root shell)")
		}
		if found {
			switch {
			case s.empty:
				a.State, a.Note = "empty_password", "no password is needed to log in with it where passwords are allowed"
			case s.expire >= 0 && s.expire < today:
				a.State = "expired"
			case s.lockMark:
				a.State = "locked"
			default:
				a.State = "ok"
				a.NeverExpires = s.max < 0 || s.max >= 99999
			}
		}
		if u.uid == 0 && u.name != "root" {
			a.Note = strings.TrimSpace(a.Note + " it has the same rights as root")
		}
		r.Accounts = append(r.Accounts, a)
	}
	sort.SliceStable(r.Accounts, func(i, j int) bool { return securityRank(r.Accounts[i]) < securityRank(r.Accounts[j]) })
}

func securityRank(a *pb.SecurityAccount) int {
	switch {
	case a.State == "empty_password":
		return 0
	case a.Uid == 0 && a.Name != "root":
		return 1
	case a.Sudo:
		return 2
	}
	return 3
}

func securityWarnings(e sysEnv, sd sudoersRead, r *pb.GetSecurityResponse) {
	w := func(s string) { r.Warnings = append(r.Warnings, s) }
	if a := r.AutoUpdates; a != nil && a.Known && !a.Enabled {
		w("security updates are not installed automatically on this node")
	}
	if m := r.Mac; m != nil && m.Known && (m.System == "none" || m.Mode == "disabled" || m.Mode == "permissive") {
		w("no mandatory access control is enforcing (" + firstNonEmpty(m.Mode, m.System) + ")")
	}
	for _, a := range r.Accounts {
		if a.State == "empty_password" {
			w("the account " + a.Name + " has an empty password")
		}
		if a.Uid == 0 && a.Name != "root" {
			w("the account " + a.Name + " has user id 0, the same as root")
		}
	}
	for _, x := range sd.rules {
		if x.allNoPasswd && x.fullRoot() && !x.negated && sudoHostApplies(e, x.host) && x.who != "root" && x.who != "%root" {
			w(x.who + " can run anything as root without a password (" + filepath.Base(x.file) + ":" + strconv.Itoa(x.line) + ")")
		}
	}
	if l := r.Logins; l != nil && l.Known && l.Total >= 50 {
		w("there were " + strconv.Itoa(int(l.Total)) + " failed SSH logins in the last " + l.Window)
	}
}

// GetSecurity reports the node's security posture. It only reads.
func (s *AgentService) GetSecurity(ctx context.Context, _ *pb.GetSecurityRequest) (*pb.GetSecurityResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	return collectSecurity(ctx, realSysEnv()), nil
}

// sudoGroup says whether a group list holds one of the groups that grant sudo on the common distributions.
func sudoGroup(groups []string) bool {
	for _, g := range groups {
		if g == "sudo" || g == "wheel" || g == "admin" {
			return true
		}
	}
	return false
}
