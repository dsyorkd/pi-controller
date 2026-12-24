package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The SSH view only reads. It asks sshd itself what it would do (sshd -T, with
// Match blocks evaluated for each user), because the config file alone does not
// say: an earlier file or a Match block can win. Keys are shown as fingerprints
// and never as anything a person could copy back as a secret, and nothing under
// a user's home is followed through a symlink.

const (
	sshConfigDir     = "/etc/ssh"
	sshMainConfig    = "/etc/ssh/sshd_config"
	sshDropinDir     = "/etc/ssh/sshd_config.d"
	maxSSHUsers      = 50
	maxSSHKeys       = 100
	maxSSHKeyFile    = 64 << 10
	maxSSHConfigFile = 256 << 10
	maxSSHConfigs    = 50
	maxSSHHostKeys   = 8
)

// sshShown are the settings the page lists, in this order.
var sshShown = []string{
	"port", "listenaddress", "permitrootlogin", "passwordauthentication", "pubkeyauthentication",
	"kbdinteractiveauthentication", "authenticationmethods", "permitemptypasswords", "usepam",
	"allowusers", "allowgroups", "denyusers", "denygroups", "maxauthtries", "logingracetime",
	"x11forwarding", "allowtcpforwarding", "authorizedkeysfile", "authorizedkeyscommand", "authorizedkeyscommanduser", "authorizedprincipalsfile", "authorizedprincipalscommand", "trustedusercakeys", "revokedkeys", "strictmodes", "clientaliveinterval", "clientalivecountmax",
}

// multiValued settings add up: every line counts, not only the first.
var sshMulti = map[string]bool{
	"port": true, "listenaddress": true, "hostkey": true, "allowusers": true, "allowgroups": true, "denyusers": true,
	"denygroups": true, "acceptenv": true, "subsystem": true, "setenv": true, "include": true, "authenticationmethods": false,
}

type sshCfgLine struct {
	file    string
	line    int
	key     string
	val     string
	inMatch bool
}

// sshConfig is the main file and what it includes, read the way sshd reads them.
type sshConfig struct {
	files    []string
	lines    []sshCfgLine
	dropins  bool // an Include reaches the drop-in directory
	dropinAt int  // how many lines had been read when the drop-in directory was included
	hasMatch bool
	cut      bool
}

func readSSHConfig(e sysEnv) *sshConfig {
	c := &sshConfig{}
	seen := map[string]bool{}
	var read func(path string, depth int, inMatch *bool)
	read = func(path string, depth int, inMatch *bool) {
		if depth > 5 || len(c.files) >= maxSSHConfigs || seen[path] {
			c.cut = c.cut || len(c.files) >= maxSSHConfigs
			return
		}
		f, err := os.Open(e.fs.path(path))
		if err != nil {
			return
		}
		defer f.Close()
		seen[path] = true
		c.files = append(c.files, path)
		sc := bufio.NewScanner(&limitedReader{r: f, left: maxSSHConfigFile})
		n := 0
		for sc.Scan() {
			n++
			t := strings.TrimSpace(sc.Text())
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			key, val, _ := strings.Cut(t, " ")
			if i := strings.IndexAny(t, " \t="); i > 0 {
				key, val = t[:i], strings.TrimSpace(strings.TrimLeft(t[i:], " \t="))
			}
			key = strings.ToLower(key)
			switch key {
			case "match":
				*inMatch = true
				c.hasMatch = true
				c.lines = append(c.lines, sshCfgLine{path, n, key, val, true})
			case "include":
				for _, pat := range strings.Fields(val) {
					if !filepath.IsAbs(pat) {
						pat = filepath.Join(sshConfigDir, pat)
					}
					if filepath.Dir(pat) == sshDropinDir || strings.HasPrefix(pat, sshDropinDir+"/") {
						if !*inMatch && !c.dropins {
							c.dropins, c.dropinAt = true, len(c.lines)
						}
					}
					matches, _ := filepath.Glob(e.fs.path(pat))
					sort.Strings(matches)
					for _, m := range matches {
						rel, err := filepath.Rel(e.fs.path("/"), m)
						if err != nil {
							continue
						}
						read("/"+rel, depth+1, inMatch)
					}
				}
			default:
				c.lines = append(c.lines, sshCfgLine{path, n, key, strings.TrimSpace(val), *inMatch})
			}
		}
	}
	inMatch := false
	read(sshMainConfig, 0, &inMatch)
	return c
}

// limitedReader stops a file that is far larger than any sshd config.
type limitedReader struct {
	r    *os.File
	left int
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, fmt.Errorf("file too large")
	}
	if len(p) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= n
	return n, err
}

// sshEffective parses "sshd -T" output: a keyword and its values per line, repeated for lists.
func sshEffective(out []byte) map[string][]string {
	m := map[string][]string{}
	for _, l := range lines(out) {
		k, v, _ := strings.Cut(l, " ")
		m[strings.ToLower(k)] = append(m[strings.ToLower(k)], strings.TrimSpace(v))
	}
	return m
}

func sshdBinary(e sysEnv) string {
	for _, p := range []string{"sshd", "/usr/sbin/sshd", "/usr/local/sbin/sshd"} {
		if e.has(p) {
			return p
		}
	}
	return ""
}

// passwdEntry is one line of /etc/passwd.
type passwdEntry struct {
	name, home, shell string
	uid, gid          uint32
}

func readPasswd(e sysEnv) []passwdEntry {
	b, err := os.ReadFile(e.fs.path("/etc/passwd"))
	if err != nil {
		return nil
	}
	var out []passwdEntry
	for _, l := range lines(b) {
		f := strings.Split(l, ":")
		if len(f) < 7 {
			continue
		}
		uid, e1 := strconv.ParseUint(f[2], 10, 32)
		gid, e2 := strconv.ParseUint(f[3], 10, 32)
		if e1 != nil || e2 != nil {
			continue
		}
		out = append(out, passwdEntry{name: f[0], uid: uint32(uid), gid: uint32(gid), home: f[5], shell: f[6]})
	}
	return out
}

func loginShell(sh string) bool {
	base := filepath.Base(sh)
	switch base {
	case "nologin", "false", "sync", "shutdown", "halt", ".":
		return false
	}
	return sh != ""
}

// groupsOf lists a user's group names: the primary one and every one that names the user.
func groupsOf(e sysEnv, u passwdEntry) []string {
	b, err := os.ReadFile(e.fs.path("/etc/group"))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range lines(b) {
		f := strings.Split(l, ":")
		if len(f) < 4 {
			continue
		}
		if gid, err := strconv.ParseUint(f[2], 10, 32); err == nil && uint32(gid) == u.gid {
			out = append(out, f[0])
			continue
		}
		for _, m := range strings.Split(f[3], ",") {
			if m == u.name {
				out = append(out, f[0])
				break
			}
		}
	}
	return out
}

// canSudo is a good guess from the groups every common system uses and from the sudoers files.
func canSudo(e sysEnv, u passwdEntry, groups []string) bool {
	for _, g := range groups {
		if g == "sudo" || g == "wheel" || g == "admin" {
			return true
		}
	}
	files := []string{"/etc/sudoers"}
	if ents, err := os.ReadDir(e.fs.path("/etc/sudoers.d")); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() && !strings.ContainsAny(ent.Name(), ".~") {
				files = append(files, "/etc/sudoers.d/"+ent.Name())
			}
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil {
			continue
		}
		for _, l := range lines(b) {
			if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "Defaults") {
				continue
			}
			first := strings.Fields(l)
			if len(first) == 0 {
				continue
			}
			if first[0] == u.name || first[0] == "%"+u.name {
				return true
			}
			for _, g := range groups {
				if first[0] == "%"+g && g != "" && strings.Contains(l, "ALL") {
					return true
				}
			}
		}
	}
	return false
}

// sshMatchName is how sshd matches a user or group against a pattern list: * and ? only.
func sshMatchName(pats []string, name string) bool {
	for _, p := range pats {
		p = strings.TrimSpace(p)
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if i := strings.Index(p, "@"); i > 0 {
			p = p[:i] // user@host: the host part is not known here
		}
		if ok, _ := filepath.Match(p, name); ok && !neg {
			return true
		}
	}
	return false
}

func sshAllowed(eff map[string][]string, name string, groups []string) bool {
	list := func(k string) []string {
		var out []string
		for _, v := range eff[k] {
			out = append(out, strings.Fields(v)...)
		}
		return out
	}
	if sshMatchName(list("denyusers"), name) {
		return false
	}
	if au := list("allowusers"); len(au) > 0 && !sshMatchName(au, name) {
		return false
	}
	for _, g := range groups {
		if sshMatchName(list("denygroups"), g) {
			return false
		}
	}
	if ag := list("allowgroups"); len(ag) > 0 {
		in := false
		for _, g := range groups {
			in = in || sshMatchName(ag, g)
		}
		if !in {
			return false
		}
	}
	return true
}

func first(m map[string][]string, k string) string {
	if v := m[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// sshKeyFiles turns AuthorizedKeysFile into paths for one user: %h home, %u name, %U uid, %% a percent.
func sshKeyFiles(setting string, u passwdEntry) []string {
	var out []string
	for _, f := range strings.Fields(setting) {
		if strings.EqualFold(f, "none") {
			return nil
		}
		f = strings.NewReplacer("%h", u.home, "%u", u.name, "%U", strconv.FormatUint(uint64(u.uid), 10), "%%", "%").Replace(f)
		if !filepath.IsAbs(f) {
			f = filepath.Join(u.home, f)
		}
		out = append(out, filepath.Clean(f))
	}
	return out
}

var errUnsafe = fmt.Errorf("unsafe")

const (
	sshOpenDir  = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	sshOpenFile = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	sshUserWait = 3 * time.Second
)

// onNetworkFS says which filesystem a path is on when that is a network or FUSE one.
func onNetworkFS(e sysEnv, path string) string {
	b, err := os.ReadFile(e.fs.path("/proc/self/mountinfo"))
	if err != nil {
		return ""
	}
	best, bestType := "", ""
	for _, l := range strings.Split(string(b), "\n") {
		pre, post, ok := strings.Cut(l, " - ")
		f := strings.Fields(pre)
		g := strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 1 {
			continue
		}
		mp := f[4]
		if (path == mp || strings.HasPrefix(path, strings.TrimRight(mp, "/")+"/") || mp == "/") && len(mp) >= len(best) {
			best, bestType = mp, g[0]
		}
	}
	if networkFS[bestType] || strings.HasPrefix(bestType, "fuse") {
		return bestType
	}
	return ""
}

// safeKeyFile reads a key file for a user without being led astray. Below the user's home each part of the
// path is opened from the one before it with O_NOFOLLOW, so a folder swapped for a symlink after a check
// cannot redirect the read, and what is checked is the open descriptor, not the path. A file that is not a
// regular file (a FIFO would block for good) is never read. Folders must belong to the user or root and not
// be writable by others, or sshd's StrictModes would refuse them; that is said, not hidden.
func safeKeyFile(e sysEnv, u passwdEntry, path string) (data []byte, warn string, err error) {
	home := strings.TrimRight(u.home, "/")
	inHome := home != "" && strings.HasPrefix(path, home+"/")
	self := os.Getuid()
	okOwner := func(uid uint32) bool {
		return uid == 0 || inHome && uid == u.uid || int(uid) == self && e.fs.root != "/"
	}
	var dirs []string
	dirPath := e.fs.path(filepath.Dir(path))
	label := filepath.Dir(path)
	if inHome {
		rel, _ := filepath.Rel(home, filepath.Dir(path))
		dirPath, label = e.fs.path(home), home
		if rel != "." {
			dirs = strings.Split(rel, "/")
		}
	}
	fd, err := unix.Open(dirPath, sshOpenDir&^unix.O_NOFOLLOW, 0) // the home or the folder itself may be a link an administrator made
	if err != nil {
		return nil, "", err
	}
	for _, part := range dirs {
		next, err := unix.Openat(fd, part, sshOpenDir, 0)
		_ = unix.Close(fd)
		label = filepath.Join(label, part)
		if err != nil {
			if err == unix.ELOOP || err == unix.ENOTDIR {
				return nil, label + " is a symbolic link or not a folder, so its keys are not read (sshd would not trust it either)", errUnsafe
			}
			return nil, "", err
		}
		fd = next
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			_ = unix.Close(fd)
			return nil, "", err
		}
		if !okOwner(st.Uid) {
			_ = unix.Close(fd)
			return nil, label + " belongs to someone else, so sshd ignores the keys in it", errUnsafe
		}
		if st.Mode&0o022 != 0 {
			warn = label + " can be written by others, so sshd refuses the keys in it while StrictModes is on"
		}
	}
	defer unix.Close(fd)
	ffd, err := unix.Openat(fd, filepath.Base(path), sshOpenFile, 0)
	if err != nil {
		if err == unix.ELOOP {
			return nil, path + " is a symbolic link, so its keys are not read", errUnsafe
		}
		return nil, "", err
	}
	f := os.NewFile(uintptr(ffd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(ffd, &st); err != nil {
		return nil, "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, path + " is not a regular file, so it is not read", errUnsafe
	}
	if !okOwner(st.Uid) {
		return nil, path + " belongs to someone else, so sshd ignores it", errUnsafe
	}
	if st.Mode&0o022 != 0 {
		warn = path + " can be written by others, so sshd refuses it while StrictModes is on"
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxSSHKeyFile+1))
	if err != nil {
		return nil, warn, err
	}
	if len(buf) > maxSSHKeyFile {
		return buf[:maxSSHKeyFile], warn + " (more than can be read here; the list is cut short)", nil
	}
	return buf, warn, nil
}

var sshOptName = regexp.MustCompile(`^([A-Za-z0-9-]+)(?:=(.*))?$`)

// sshRestrictions names a key's options. A forced command is named, never shown.
func sshRestrictions(opts []string) string {
	var out []string
	for _, o := range opts {
		m := sshOptName.FindStringSubmatch(o)
		if m == nil {
			continue
		}
		name := strings.ToLower(m[1])
		switch name {
		case "from":
			out = append(out, "from="+strings.Trim(m[2], `"`))
		case "command":
			out = append(out, "forced command")
		default:
			out = append(out, name)
		}
	}
	return clip(strings.Join(out, ", "), 200)
}

// toInt32 keeps a count or a port inside int32.
func toInt32(n int) int32 {
	if n > 1<<31-1 {
		return 1<<31 - 1
	}
	if n < 0 {
		return 0
	}
	return int32(n)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// parseKeyFile lists the public keys in an authorized_keys file by fingerprint. A line that is not a public
// key is counted, never repeated, and a private key is flagged.
func parseKeyFile(file string, data []byte) (keys []*pb.SSHKey, warns []string) {
	bad, priv := 0, false
	for i, l := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.Contains(t, "PRIVATE KEY") {
			priv = true
			continue
		}
		pub, comment, opts, _, err := ssh.ParseAuthorizedKey([]byte(t))
		if err != nil {
			bad++
			continue
		}
		if len(keys) >= maxSSHKeys {
			warns = append(warns, "more keys than can be shown here")
			break
		}
		keys = append(keys, &pb.SSHKey{Type: pub.Type(), Fingerprint: ssh.FingerprintSHA256(pub), Comment: clip(comment, 80), Restrictions: sshRestrictions(opts), File: file, Line: toInt32(i + 1)})
	}
	if bad > 0 {
		warns = append(warns, fmt.Sprintf("%s has %d lines that are not public keys", file, bad))
	}
	if priv {
		warns = append(warns, file+" seems to hold a private key; it should not be on this node")
	}
	return keys, warns
}

func collectSSH(ctx context.Context, e sysEnv) *pb.GetSSHResponse {
	resp := &pb.GetSSHResponse{}
	bin := sshdBinary(e)
	if bin == "" {
		return resp
	}
	resp.Installed = true
	warn := func(f string, a ...any) { resp.Warnings = append(resp.Warnings, fmt.Sprintf(f, a...)) }
	cfg := readSSHConfig(e)
	resp.ConfigFiles, resp.MatchBlocks, resp.DropinsRead, resp.DropinDir = cfg.files, cfg.hasMatch, cfg.dropins, sshDropinDir
	if out, err := fwRun(ctx, e, bin, "-t"); err != nil {
		resp.ConfigError = clip(firstLine(string(out), nil), 300)
		if resp.ConfigError == "" {
			resp.ConfigError = "sshd -t failed: " + clip(err.Error(), 200)
		}
	} else {
		resp.ConfigValid = true
	}
	eff := map[string][]string{}
	if out, err := fwRun(ctx, e, bin, "-T"); err == nil {
		eff = sshEffective(out)
		resp.SettingsKnown = true
	} else {
		warn("sshd would not say what it does (%v); it needs root and a readable configuration, so the settings below come from the files only", clip(err.Error(), 100))
	}
	sshSettings(resp, cfg, eff)
	for _, k := range []string{"authorizedkeyscommand", "authorizedprincipalsfile", "authorizedprincipalscommand", "trustedusercakeys"} {
		if v := strings.Join(eff[k], " "); v != "" && v != "none" {
			resp.OtherLoginSources = append(resp.OtherLoginSources, k+" "+clip(v, 100))
		}
	}
	sshService(ctx, e, resp)
	var listen []*pb.ListeningPort
	if out, err := fwRun(ctx, e, "ss", "-H", "-tulnp"); err == nil && e.has("ss") {
		listen = parseListening(out)
	}
	seenPort := map[int32]bool{}
	for _, l := range listen {
		if l.Protocol == "tcp" && l.Process == "sshd" && !seenPort[l.Port] {
			seenPort[l.Port] = true
			resp.Ports = append(resp.Ports, l.Port)
		}
	}
	if resp.SocketActivated {
		for _, p := range sshSocketPorts(ctx, e) {
			if !seenPort[p] {
				seenPort[p] = true
				resp.Ports = append(resp.Ports, p)
			}
		}
	}
	sort.Slice(resp.Ports, func(i, j int) bool { return resp.Ports[i] < resp.Ports[j] })
	resp.ListenAddresses = eff["listenaddress"]
	if out, err := fwRun(ctx, e, "ss", "-H", "-tnp"); err == nil {
		resp.SessionsKnown = true
		for _, l := range lines(out) {
			f := strings.Fields(l)
			if len(f) > 3 && strings.HasPrefix(f[0], "ESTAB") && strings.Contains(l, `"sshd"`) {
				_, port := splitHostPort(f[3])
				if seenPort[toInt32(port)] {
					resp.Sessions++
					resp.SessionPorts = append(resp.SessionPorts, toInt32(port))
				}
			}
		}
	}
	sshUsers(ctx, e, bin, resp, eff, cfg.hasMatch)
	sshHostKeys(e, resp, eff)
	if b, err := os.ReadFile(e.fs.path("/sys/fs/selinux/enforce")); err == nil {
		resp.Selinux = map[string]string{"1": "enforcing", "0": "permissive"}[strings.TrimSpace(string(b))]
	} else if _, err := os.Stat(e.fs.path("/sys/fs/selinux")); err != nil && e.has("getenforce") {
		resp.Selinux = "disabled"
	}
	sshWarnings(resp, cfg, eff)
	return resp
}

// sshSettings lists the shown settings with the value sshd uses and the line that sets it.
func sshSettings(resp *pb.GetSSHResponse, cfg *sshConfig, eff map[string][]string) {
	for _, k := range sshShown {
		var lineHits []sshCfgLine
		for _, l := range cfg.lines {
			if l.key == k {
				lineHits = append(lineHits, l)
			}
		}
		s := &pb.SSHSetting{Name: k}
		if v := eff[k]; len(v) > 0 {
			s.Value = clip(strings.Join(v, " "), 200)
		} else if len(lineHits) > 0 {
			var vals []string
			for _, l := range lineHits {
				if !l.inMatch {
					vals = append(vals, l.val)
				}
			}
			s.Value = clip(strings.Join(vals, " "), 200)
		} else {
			continue
		}
		s.Source = "default"
		var top []sshCfgLine
		for _, l := range lineHits {
			if !l.inMatch {
				top = append(top, l)
			}
		}
		if len(top) > 0 {
			s.Source = top[0].file + ":" + strconv.Itoa(top[0].line)
			if !sshMulti[k] {
				for _, l := range top[1:] {
					if l.file != top[0].file || l.val != top[0].val {
						s.Note = fmt.Sprintf("%s:%d also sets it to %q, but the first value wins", l.file, l.line, clip(l.val, 40))
						break
					}
				}
			}
		}
		for _, l := range lineHits {
			if l.inMatch {
				s.Note = strings.TrimSpace(s.Note + " A Match block can change it for some users.")
				break
			}
		}
		resp.Settings = append(resp.Settings, s)
	}
}

func sshService(ctx context.Context, e sysEnv, resp *pb.GetSSHResponse) {
	if !e.has("systemctl") {
		return
	}
	// A unit that does not exist reads as "inactive", so the ones that exist are found first.
	out, _ := fwRun(ctx, e, "systemctl", "list-unit-files", "--no-legend", "--no-pager", "ssh.service", "sshd.service", "ssh.socket", "sshd.socket")
	var units []string
	for _, l := range lines(out) {
		if f := strings.Fields(l); len(f) > 0 {
			units = append(units, f[0])
		}
	}
	if len(units) == 0 {
		return
	}
	out, _ = fwRun(ctx, e, "systemctl", append([]string{"is-active"}, units...)...)
	states := lines(out)
	for i, u := range units {
		if i >= len(states) {
			break
		}
		switch {
		case strings.HasSuffix(u, ".socket"):
			resp.SocketActivated = resp.SocketActivated || states[i] == "active"
		case resp.Service == "" || states[i] == "active":
			resp.Service, resp.ServiceState = u, states[i]
		}
	}
}

var socketListen = regexp.MustCompile(`:(\d+) \(Stream\)`)

func sshSocketPorts(ctx context.Context, e sysEnv) []int32 {
	var ports []int32
	for _, u := range []string{"ssh.socket", "sshd.socket"} {
		out, err := fwRun(ctx, e, "systemctl", "show", u, "-p", "Listen")
		if err != nil {
			continue
		}
		for _, m := range socketListen.FindAllStringSubmatch(string(out), -1) {
			if p, err := strconv.ParseUint(m[1], 10, 16); err == nil {
				ports = append(ports, toInt32(int(p)))
			}
		}
	}
	return ports
}

// sshUserName is what sshd's -C option can safely carry: a comma or an equals sign would change the other fields.
var sshUserName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*\$?$`)

// sshOtherAddress is a documentation address (RFC 5737): a stand-in for "someone on the network".
const sshOtherAddress = "user=%s,host=remote.example.net,addr=192.0.2.1"

// sshDiffers lists the settings that decide whether a person gets in and that differ between two answers.
func sshDiffers(a, b map[string][]string) bool {
	for _, k := range []string{"passwordauthentication", "pubkeyauthentication", "permitrootlogin", "authenticationmethods", "allowusers", "denyusers", "allowgroups", "denygroups", "kbdinteractiveauthentication", "authorizedkeysfile"} {
		if strings.Join(a[k], "|") != strings.Join(b[k], "|") {
			return true
		}
	}
	return false
}

func sshUsers(ctx context.Context, e sysEnv, bin string, resp *pb.GetSSHResponse, eff map[string][]string, matchBlocks bool) {
	for _, u := range readPasswd(e) {
		if (u.uid != 0 && (u.uid < 1000 || u.uid >= 60000)) || !loginShell(u.shell) {
			continue
		}
		if !sshUserName.MatchString(u.name) {
			resp.Warnings = append(resp.Warnings, fmt.Sprintf("an account with an unusual name (%q) is not shown", clip(u.name, 40)))
			continue
		}
		if len(resp.Users) >= maxSSHUsers {
			resp.Truncated = true
			break
		}
		groups := groupsOf(e, u)
		su := &pb.SSHUser{Name: u.name, Uid: u.uid, Home: u.home, CanLogin: true, Sudo: canSudo(e, u, groups)}
		sh, shFound := readShadow(e, u.name)
		su.AccountState = accountState(sh, shFound, first(eff, "usepam") == "yes", time.Now())
		su.SudoBasis = sudoBasis(e, u, groups, sh, shFound)
		switch su.AccountState {
		case "locked", "expired", "password_expired", "unknown":
			su.Warnings = append(su.Warnings, "the account is "+strings.ReplaceAll(su.AccountState, "_", " ")+", so a key may not let it in")
		}
		ueff := eff
		if resp.SettingsKnown {
			if out, err := fwRun(ctx, e, bin, "-T", "-C", "user="+u.name+",host=localhost,addr=127.0.0.1"); err == nil {
				ueff, su.Answered = sshEffective(out), true
			} else {
				su.Warnings = append(su.Warnings, "sshd would not say what it does for this user")
			}
			if su.Answered && matchBlocks {
				if out, err := fwRun(ctx, e, bin, "-T", "-C", fmt.Sprintf(sshOtherAddress, u.name)); err == nil {
					if remote := sshEffective(out); sshDiffers(ueff, remote) {
						su.AddressDependent = true
						su.Warnings = append(su.Warnings, "sshd treats connections from other addresses differently (password login there: "+first(remote, "passwordauthentication")+")")
					}
				} else {
					su.AddressDependent = true // not knowing is not "the same"
					su.Warnings = append(su.Warnings, "sshd would not say what it does for connections from other addresses")
				}
			}
		}
		su.PasswordAuth, su.PubkeyAuth = first(ueff, "passwordauthentication"), first(ueff, "pubkeyauthentication")
		su.Allowed = su.Answered && sshAllowed(ueff, u.name, groups)
		if u.uid == 0 {
			su.RootLogin = first(ueff, "permitrootlogin")
			if su.RootLogin == "no" {
				su.Allowed = false
			}
		}
		files := first(ueff, "authorizedkeysfile")
		if files == "" {
			files = ".ssh/authorized_keys .ssh/authorized_keys2"
		}
		sshReadUserKeys(ctx, e, u, files, su)
		resp.Users = append(resp.Users, su)
	}
}

// sshReadUserKeys reads one user's key files, giving up on a home that does not answer so one stuck
// home (a dead network mount) does not hold up the others.
func sshReadUserKeys(ctx context.Context, e sysEnv, u passwdEntry, files string, su *pb.SSHUser) {
	if fsType := onNetworkFS(e, u.home); fsType != "" {
		su.Warnings = append(su.Warnings, "the home folder is on a network or FUSE filesystem ("+fsType+"), so its keys were not read")
		return
	}
	type result struct {
		keys  []*pb.SSHKey
		warns []string
	}
	done := make(chan result, 1)
	go func() {
		var r result
		for _, f := range sshKeyFiles(files, u) {
			data, w, err := safeKeyFile(e, u, f)
			if w != "" {
				r.warns = append(r.warns, w)
			}
			if err != nil {
				continue
			}
			ks, ws := parseKeyFile(f, data)
			r.keys = append(r.keys, ks...)
			r.warns = append(r.warns, ws...)
		}
		done <- r
	}()
	select {
	case r := <-done:
		su.Keys, su.Warnings = append(su.Keys, r.keys...), append(su.Warnings, r.warns...)
	case <-time.After(sshUserWait):
		su.Warnings = append(su.Warnings, "the keys could not be read in time (the home folder did not answer)")
	case <-ctx.Done():
	}
}

func sshHostKeys(e sysEnv, resp *pb.GetSSHResponse, eff map[string][]string) {
	paths := eff["hostkey"]
	if len(paths) == 0 {
		for _, t := range []string{"ed25519", "ecdsa", "rsa"} {
			paths = append(paths, "/etc/ssh/ssh_host_"+t+"_key")
		}
	}
	for _, p := range paths {
		if len(resp.HostKeys) >= maxSSHHostKeys {
			break
		}
		b, err := os.ReadFile(e.fs.path(p + ".pub"))
		if err != nil {
			continue
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey(b)
		if err != nil {
			continue
		}
		resp.HostKeys = append(resp.HostKeys, &pb.SSHHostKey{Type: pub.Type(), Fingerprint: ssh.FingerprintSHA256(pub), Path: p})
	}
}

// sshWarnings says what a person should look at first.
func sshWarnings(resp *pb.GetSSHResponse, cfg *sshConfig, eff map[string][]string) {
	add := func(f string, a ...any) { resp.Warnings = append(resp.Warnings, fmt.Sprintf(f, a...)) }
	if !resp.ConfigValid && resp.ConfigError != "" {
		add("sshd does not accept its configuration (%s); a restart or reload would fail", resp.ConfigError)
	}
	if !cfg.dropins {
		add("the main configuration does not include %s, so a drop-in file there would not be read", sshDropinDir)
	}
	if first(eff, "permitemptypasswords") == "yes" {
		add("empty passwords are allowed")
	}
	if first(eff, "permitrootlogin") == "yes" {
		add("root may log in with a password")
	}
	if first(eff, "passwordauthentication") == "yes" {
		add("passwords are accepted for login, which anyone who can reach the node can guess at")
	}
	keyed := false
	for _, u := range resp.Users {
		keyed = keyed || len(u.Keys) > 0
	}
	if len(resp.OtherLoginSources) > 0 {
		add("keys or certificates may also come from %s, so the key list is not everything that lets people in", strings.Join(resp.OtherLoginSources, "; "))
	} else if resp.SettingsKnown && len(resp.Users) > 0 && !keyed && first(eff, "passwordauthentication") == "no" {
		add("passwords are off and no user has an authorized key: nobody can log in over SSH")
	}
	if cfg.hasMatch {
		add("the configuration has Match blocks; what is shown for each account is for a connection from the node itself, and a rule for some addresses can change it")
	}
	if resp.SocketActivated {
		add("ssh.socket owns the port: changing Port in the configuration has no effect until the socket is changed too")
	}
	if cfg.cut {
		resp.Truncated = true
	}
}

// GetSSH reports how the node's sshd is set up and who can log in. It only reads.
func (s *AgentService) GetSSH(ctx context.Context, _ *pb.GetSSHRequest) (*pb.GetSSHResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	return collectSSH(ctx, realSysEnv()), nil
}
