package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// cmdTimeout bounds every command the inventory runs.
const cmdTimeout = 15 * time.Second

// inventoryTimeout bounds one whole GetSystemInventory call.
const inventoryTimeout = 30 * time.Second

// statTimeout is how long one mount may take to answer before it is skipped.
const statTimeout = 2 * time.Second

// runFunc runs a command and returns its standard output. Tests replace it
// with a fake; the inventory only ever runs fixed, read-only commands.
type runFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// statfsFunc reports the size of a mounted filesystem.
type statfsFunc func(path string) (total, used, avail int64, err error)

// sysEnv is everything the inventory touches outside its own process, so tests
// can swap the file tree and the commands.
type sysEnv struct {
	fs       netFS
	run      runFunc
	runLong  runFunc   // for commands that take minutes and whose own messages matter; nil means run
	runIn    runInFunc // runs a command that reads a script from its standard input; nil means none can
	has      func(binary string) bool
	statfs   statfsFunc
	statWait time.Duration
	readBoot func(e sysEnv, disk string) (bool, error) // reads a disk's boot partition; nil means the real read
	hostname func() (string, error)
	arch     string
}

func realSysEnv() sysEnv {
	return sysEnv{
		fs:      netFS{root: "/"},
		run:     runCommand,
		runLong: runLongCommand,
		runIn:   runWithInput,
		has:     func(b string) bool { _, err := exec.LookPath(b); return err == nil },
		statfs: func(path string) (int64, int64, int64, error) {
			var st syscall.Statfs_t
			if err := syscall.Statfs(path, &st); err != nil {
				return 0, 0, 0, err
			}
			bs := int64(st.Bsize) //nolint:unconvert // differs per platform
			total := int64(st.Blocks) * bs
			return total, total - int64(st.Bfree)*bs, int64(st.Bavail) * bs, nil
		},
		statWait: statTimeout,
		hostname: os.Hostname,
		arch:     runtime.GOARCH,
	}
}

// maxCmdOutput caps what one command may print; a variable so tests can lower it.
var maxCmdOutput = 4 << 20

// errOutputTruncated is returned with the first maxCmdOutput bytes when a
// command printed more. The command is stopped.
var errOutputTruncated = errors.New("command output was cut off")

// limitedBuffer keeps the first limit bytes and stops the command after that.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	cancel    context.CancelFunc
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.limit - l.buf.Len(); len(p) > room {
		l.buf.Write(p[:max(room, 0)])
		l.truncated = true
		l.cancel()
		return len(p), nil
	}
	return l.buf.Write(p)
}

// runCommand runs name with args and no shell. A non-zero exit still returns
// the output, because tools such as dnf use the exit code to mean "updates".
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	cmd.WaitDelay = 2 * time.Second
	out := &limitedBuffer{limit: maxCmdOutput, cancel: cancel}
	cmd.Stdout = out
	err := cmd.Run()
	if out.truncated {
		return out.buf.Bytes(), errOutputTruncated
	}
	return out.buf.Bytes(), err
}

// GetSystemInventory reports the node's disks, mounts, services, pending
// updates, time sync and DNS. It only reads; nothing on the node changes.
func (s *AgentService) GetSystemInventory(ctx context.Context, _ *pb.GetSystemInventoryRequest) (*pb.GetSystemInventoryResponse, error) {
	// One deadline for the whole call: the collectors run one after another
	// and must not outlast the controller's own timeout.
	ctx, cancel := context.WithTimeout(ctx, inventoryTimeout)
	defer cancel()
	return collectInventory(ctx, realSysEnv()), nil
}

func collectInventory(ctx context.Context, e sysEnv) *pb.GetSystemInventoryResponse {
	resp := &pb.GetSystemInventoryResponse{Architecture: e.arch, Timestamp: timestamppb.Now()}
	warn := func(area string, err error) {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("%s: %v", area, err))
	}
	// A command whose output was cut off still answers, with a warning.
	raw := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := raw(ctx, name, args...)
		if errors.Is(err, errOutputTruncated) {
			warn(name, fmt.Errorf("output truncated at %d bytes", maxCmdOutput))
			return out, nil
		}
		return out, err
	}
	if h, err := e.hostname(); err == nil {
		resp.Hostname = h
	}
	resp.OsName = osPrettyName(e.fs)
	resp.PackageManager = detectPackageManager(e.has)
	if e.has("systemctl") && pathExists(e.fs.path("/run/systemd/system")) {
		resp.InitSystem = "systemd"
	}

	mounts, slow, err := collectMounts(e)
	if err != nil {
		warn("mounts", err)
	}
	resp.Mounts = mounts
	if len(slow) > 0 {
		warn("mounts", fmt.Errorf("no answer in time, sizes left empty for: %s", strings.Join(slow, ", ")))
	}
	resp.Netboot, resp.NetbootReason = detectNetboot(e.fs)
	resp.Watchdog = collectWatchdog(e)

	if e.has("lsblk") {
		devs, err := collectBlockDevices(ctx, e)
		if err != nil {
			warn("disks", err)
		}
		resp.BlockDevices = devs
	} else {
		warn("disks", fmt.Errorf("lsblk is not installed"))
	}

	resp.Time = collectTime(ctx, e)
	resp.Dns = collectDNS(e)

	if resp.InitSystem == "systemd" {
		svcs, err := collectServices(ctx, e)
		if err != nil {
			warn("services", err)
		}
		resp.Services = svcs
	}
	if resp.PackageManager != "" {
		ups, err := collectUpdates(ctx, e, resp.PackageManager)
		if err != nil {
			warn("updates", err)
		}
		resp.Updates = ups
		resp.Restart = collectRestart(ctx, e, resp.PackageManager)
	}
	resp.BootFallback = collectBootFallback(ctx, e)
	return resp
}

func pathExists(p string) bool { _, err := os.Stat(p); return err == nil }

// osPrettyName reads PRETTY_NAME from os-release.
func osPrettyName(fs netFS) string {
	for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		b, err := os.ReadFile(fs.path(p))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
				return strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}
	return ""
}

// detectPackageManager picks the OS's own package manager from what is
// installed.
func detectPackageManager(has func(string) bool) string {
	for _, c := range []struct{ bin, name string }{
		{"apt-get", "apt"}, {"dnf", "dnf"}, {"apk", "apk"}, {"pacman", "pacman"}, {"zypper", "zypper"},
	} {
		if has(c.bin) {
			return c.name
		}
	}
	return ""
}

// pseudoFS are mounts that are not storage.
var pseudoFS = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "cgroup": true, "cgroup2": true,
	"securityfs": true, "debugfs": true, "tracefs": true, "configfs": true, "fusectl": true, "pstore": true,
	"bpf": true, "mqueue": true, "hugetlbfs": true, "autofs": true, "binfmt_misc": true, "efivarfs": true,
	"overlay": true, "nsfs": true, "ramfs": true, "rpc_pipefs": true, "selinuxfs": true, "squashfs": true,
}

var networkFS = map[string]bool{"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "9p": true, "sshfs": true, "fuse.sshfs": true, "glusterfs": true, "ceph": true}

type mountEntry struct{ source, target, fstype, options string }

func parseMounts(fs netFS) ([]mountEntry, error) {
	f, err := os.Open(fs.path("/proc/self/mounts"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []mountEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		out = append(out, mountEntry{unescapeMount(fields[0]), unescapeMount(fields[1]), fields[2], fields[3]})
	}
	return out, sc.Err()
}

// unescapeMount decodes the octal escapes (\040 for a space) in /proc/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// statInflight holds the paths whose statfs is still running. A hung mount
// leaves one goroutine stuck in the kernel; remembering it means repeated
// inventory calls skip that path instead of piling up more stuck goroutines.
var statInflight sync.Map

var errStatBusy = errors.New("an earlier size check is still stuck")

// statWithTimeout runs statfs but gives up after wait. Neither a network nor a
// local mount (iSCSI, a pulled disk) can hang the caller.
func statWithTimeout(e sysEnv, path string) (total, used, avail int64, err error) {
	if _, busy := statInflight.LoadOrStore(path, true); busy {
		return 0, 0, 0, errStatBusy
	}
	type result struct {
		total, used, avail int64
		err                error
	}
	ch := make(chan result, 1)
	go func() {
		defer statInflight.Delete(path)
		var r result
		r.total, r.used, r.avail, r.err = e.statfs(path)
		ch <- r
	}()
	select {
	case r := <-ch:
		return r.total, r.used, r.avail, r.err
	case <-time.After(cmp.Or(e.statWait, statTimeout)):
		return 0, 0, 0, fmt.Errorf("no answer after %s", cmp.Or(e.statWait, statTimeout))
	}
}

// collectMounts lists real mounts with their usage. Mounts that do not answer
// in time are listed without sizes and named in the second result.
func collectMounts(e sysEnv) (mounts []*pb.MountInfo, slow []string, err error) {
	entries, err := parseMounts(e.fs)
	if err != nil {
		return nil, nil, err
	}
	var wg sync.WaitGroup
	slowFlags := map[string]bool{}
	var mu sync.Mutex
	for _, m := range entries {
		if pseudoFS[m.fstype] || (m.fstype == "tmpfs" && !strings.HasPrefix(m.target, "/tmp") && m.target != "/dev/shm") {
			continue
		}
		mi := &pb.MountInfo{Source: redactSource(m.source), Target: m.target, Fstype: m.fstype, Options: redactOptions(m.options), Network: networkFS[m.fstype]}
		mounts = append(mounts, mi)
		wg.Add(1)
		go func() {
			defer wg.Done()
			total, used, avail, err := statWithTimeout(e, e.fs.path(mi.Target))
			if err != nil {
				mu.Lock()
				slowFlags[mi.Target] = true
				mu.Unlock()
				return
			}
			mi.TotalBytes, mi.UsedBytes, mi.AvailBytes = total, used, avail
		}()
	}
	wg.Wait()
	for t := range slowFlags {
		slow = append(slow, t)
	}
	sort.Strings(slow)
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Target < mounts[j].Target })
	return mounts, slow, nil
}

var (
	secretOption = regexp.MustCompile(`(?i)pass|secret|token|cred|key`)
	sourceUserRe = regexp.MustCompile(`^((?:[A-Za-z][A-Za-z0-9+.-]*:)?//)?[^/@\s]*@`)
)

// redactOptions hides the value of every mount option that looks like a
// secret (password=, credentials=, token=...), so a share's login never leaves
// the node.
func redactOptions(opts string) string {
	parts := strings.Split(opts, ",")
	for i, o := range parts {
		if k, _, ok := strings.Cut(o, "="); ok && secretOption.MatchString(k) {
			parts[i] = k + "=<hidden>"
		}
	}
	return strings.Join(parts, ",")
}

// redactSource strips user:password@ from a mount source such as
// //user:pw@host/share or user@host:/path.
func redactSource(src string) string {
	return sourceUserRe.ReplaceAllString(src, "$1")
}

// detectNetboot reports whether the root filesystem lives on the network (NFS
// root or an iSCSI disk). Later change actions refuse to touch such nodes'
// storage and network settings.
func detectNetboot(fs netFS) (bool, string) {
	entries, err := parseMounts(fs)
	if err == nil {
		for _, m := range entries {
			if m.target != "/" {
				continue
			}
			if networkFS[m.fstype] {
				return true, "the root filesystem is on " + m.fstype
			}
			if dev := strings.TrimPrefix(m.source, "/dev/"); dev != m.source && !strings.Contains(dev, "/") {
				if link, err := os.Readlink(fs.path("/sys/class/block/" + dev)); err == nil && strings.Contains(link, "/session") {
					return true, "the root disk " + m.source + " is an iSCSI disk"
				}
			}
		}
	}
	if b, err := os.ReadFile(fs.path("/proc/cmdline")); err == nil {
		cmdline := string(b)
		for _, k := range []string{"nfsroot=", "root=/dev/nfs", "netroot=", "ISCSI_", "iscsi_"} {
			if strings.Contains(cmdline, k) {
				return true, "the kernel command line boots from the network (" + strings.TrimSuffix(k, "=") + ")"
			}
		}
	}
	return false, ""
}

// flexBool and flexInt accept the different JSON shapes lsblk versions emit
// ("0", 0, false for flags; numbers or strings for sizes).
type flexBool bool

func (b *flexBool) UnmarshalJSON(d []byte) error {
	s := strings.Trim(string(d), `"`)
	*b = flexBool(s == "1" || s == "true")
	return nil
}

type flexInt int64

func (n *flexInt) UnmarshalJSON(d []byte) error {
	s := strings.Trim(string(d), `"`)
	if s == "null" || s == "" {
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	*n = flexInt(v)
	return nil
}

type lsblkNode struct {
	Name       string      `json:"name"`
	Path       string      `json:"path"`
	Type       string      `json:"type"`
	Size       flexInt     `json:"size"`
	Model      string      `json:"model"`
	Fstype     string      `json:"fstype"`
	Label      string      `json:"label"`
	Mountpoint string      `json:"mountpoint"`
	RO         flexBool    `json:"ro"`
	RM         flexBool    `json:"rm"`
	Children   []lsblkNode `json:"children"`
}

func collectBlockDevices(ctx context.Context, e sysEnv) ([]*pb.BlockDeviceInfo, error) {
	out, err := e.run(ctx, "lsblk", "--json", "--bytes", "--output", "NAME,PATH,TYPE,SIZE,MODEL,FSTYPE,LABEL,MOUNTPOINT,RO,RM")
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	return parseLsblk(out)
}

func parseLsblk(out []byte) ([]*pb.BlockDeviceInfo, error) {
	var doc struct {
		Blockdevices []lsblkNode `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("read lsblk output: %w", err)
	}
	var conv func(n lsblkNode) *pb.BlockDeviceInfo
	conv = func(n lsblkNode) *pb.BlockDeviceInfo {
		d := &pb.BlockDeviceInfo{
			Name: n.Name, Path: n.Path, Type: n.Type, SizeBytes: int64(n.Size), Model: strings.TrimSpace(n.Model),
			Fstype: n.Fstype, Label: n.Label, Mountpoint: n.Mountpoint, ReadOnly: bool(n.RO), Removable: bool(n.RM),
		}
		for _, c := range n.Children {
			d.Children = append(d.Children, conv(c))
		}
		return d
	}
	var devs []*pb.BlockDeviceInfo
	for _, n := range doc.Blockdevices {
		if n.Type == "loop" || n.Type == "ram" {
			continue
		}
		devs = append(devs, conv(n))
	}
	return devs, nil
}

func collectServices(ctx context.Context, e sysEnv) ([]*pb.ServiceInfo, error) {
	units, err := e.run(ctx, "systemctl", "list-units", "--type=service", "--all", "--no-legend", "--no-pager", "--plain")
	if err != nil && len(units) == 0 {
		return nil, fmt.Errorf("systemctl list-units: %w", err)
	}
	files, _ := e.run(ctx, "systemctl", "list-unit-files", "--type=service", "--no-legend", "--no-pager", "--plain")
	return parseServices(units, files), nil
}

func parseServices(units, files []byte) []*pb.ServiceInfo {
	enabled := map[string]string{}
	for _, line := range strings.Split(string(files), "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			enabled[f[0]] = f[1]
		}
	}
	var out []*pb.ServiceInfo
	for _, line := range strings.Split(string(units), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !strings.HasSuffix(f[0], ".service") {
			continue
		}
		out = append(out, &pb.ServiceInfo{
			Name: f[0], LoadState: f[1], ActiveState: f[2], SubState: f[3],
			Description: strings.Join(f[4:], " "), EnabledState: enabled[f[0]],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// collectUpdates lists what the package manager already knows is upgradable.
// It never refreshes the package lists, so it changes nothing and costs
// nothing; refreshing is a separate action.
func collectUpdates(ctx context.Context, e sysEnv, mgr string) ([]*pb.PackageUpdateInfo, error) {
	var out []byte
	var err error
	switch mgr {
	case "apt":
		out, err = e.run(ctx, "apt", "list", "--upgradable")
		ups := parseAptUpgradable(out)
		markSecurity(ctx, e, mgr, ups, aptPockets(out))
		return ups, cmdErr("apt list", out, err)
	case "dnf":
		out, err = e.run(ctx, "dnf", "-q", "check-update", "--cacheonly")
		// dnf exits 100 when updates exist.
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 100 {
			err = nil
		}
		ups := parseDnfCheckUpdate(out)
		markSecurity(ctx, e, mgr, ups, nil)
		return ups, cmdErr("dnf check-update", out, err)
	case "pacman":
		out, err = e.run(ctx, "pacman", "-Qu")
		ups := parsePacmanQu(out)
		markSecurity(ctx, e, mgr, ups, nil)
		return ups, cmdErr("pacman -Qu", out, err)
	case "apk":
		out, err = e.run(ctx, "apk", "version", "-l", "<")
		ups := parseApkVersion(out)
		markSecurity(ctx, e, mgr, ups, nil)
		return ups, cmdErr("apk version", out, err)
	}
	return nil, fmt.Errorf("listing updates is not supported for %s yet", mgr)
}

func cmdErr(what string, out []byte, err error) error {
	if err != nil && len(out) == 0 {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// parseAptUpgradable reads lines like
// "curl/stable 7.88.1-10+deb12u6 arm64 [upgradable from: 7.88.1-10+deb12u5]".
func parseAptUpgradable(out []byte) []*pb.PackageUpdateInfo {
	var res []*pb.PackageUpdateInfo
	for _, line := range strings.Split(string(out), "\n") {
		name, rest, ok := strings.Cut(line, "/")
		if !ok || strings.ContainsAny(name, " \t") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 2 {
			continue
		}
		u := &pb.PackageUpdateInfo{Name: name, NewVersion: f[1]}
		if _, v, ok := strings.Cut(line, "upgradable from: "); ok {
			u.CurrentVersion = strings.TrimSuffix(strings.TrimSpace(v), "]")
		}
		res = append(res, u)
	}
	return res
}

// aptPockets maps each upgradable package to the pockets that offer it.
func aptPockets(out []byte) map[string][]string {
	res := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, _, ok := strings.Cut(line, "/"); ok && !strings.ContainsAny(name, " \t") {
			if ps := aptPocketsOf(line); len(ps) > 0 {
				res[name] = ps
			}
		}
	}
	return res
}

// parseDnfCheckUpdate reads "name.arch  version  repo" lines up to the first
// blank line (later sections list obsoleted packages).
func parseDnfCheckUpdate(out []byte) []*pb.PackageUpdateInfo {
	var res []*pb.PackageUpdateInfo
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			if len(res) > 0 {
				break
			}
			continue
		}
		if len(f) != 3 || !strings.Contains(f[0], ".") {
			continue
		}
		name := f[0][:strings.LastIndex(f[0], ".")]
		res = append(res, &pb.PackageUpdateInfo{Name: name, NewVersion: f[1]})
	}
	return res
}

// parsePacmanQu reads "name old -> new" lines.
func parsePacmanQu(out []byte) []*pb.PackageUpdateInfo {
	var res []*pb.PackageUpdateInfo
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) >= 4 && f[2] == "->" {
			res = append(res, &pb.PackageUpdateInfo{Name: f[0], CurrentVersion: f[1], NewVersion: f[3]})
		}
	}
	return res
}

// parseApkVersion reads "name-1.0-r0  <  1.1-r0" lines.
func parseApkVersion(out []byte) []*pb.PackageUpdateInfo {
	var res []*pb.PackageUpdateInfo
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "<" {
			continue
		}
		// The name ends before the version, which starts at the last "-<digit>"
		// pair: name-1.0-r0 has the release after the last dash.
		cur := f[0]
		parts := strings.Split(cur, "-")
		name := cur
		if len(parts) >= 3 {
			name = strings.Join(parts[:len(parts)-2], "-")
		}
		res = append(res, &pb.PackageUpdateInfo{Name: name, CurrentVersion: strings.TrimPrefix(cur, name+"-"), NewVersion: f[2]})
	}
	return res
}

func collectTime(ctx context.Context, e sysEnv) *pb.TimeInfo {
	t := &pb.TimeInfo{}
	if e.has("timedatectl") {
		out, _ := e.run(ctx, "timedatectl", "show", "--property=Timezone", "--property=NTP", "--property=NTPSynchronized")
		parseTimedatectl(out, t)
	}
	if t.Timezone == "" {
		t.Timezone = fallbackTimezone(e.fs)
	}
	t.Service, t.Servers = timeServers(e.fs)
	return t
}

func parseTimedatectl(out []byte, t *pb.TimeInfo) {
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "Timezone":
			t.Timezone = v
		case "NTP":
			t.NtpEnabled = v == "yes"
		case "NTPSynchronized":
			t.Synchronized = v == "yes"
		}
	}
}

// fallbackTimezone reads the zone from /etc/timezone or the /etc/localtime
// link when timedatectl is not there.
func fallbackTimezone(fs netFS) string {
	if b, err := os.ReadFile(fs.path("/etc/timezone")); err == nil {
		return strings.TrimSpace(string(b))
	}
	link, err := os.Readlink(fs.path("/etc/localtime"))
	if err != nil {
		return ""
	}
	if _, zone, ok := strings.Cut(link, "zoneinfo/"); ok {
		return zone
	}
	return ""
}

// timeServers finds which time daemon is configured and its servers.
func timeServers(fs netFS) (string, []string) {
	for _, p := range []string{"/etc/chrony/chrony.conf", "/etc/chrony.conf"} {
		if b, err := os.ReadFile(fs.path(p)); err == nil {
			return "chrony", chronyServers(string(b))
		}
	}
	for _, p := range []string{"/etc/systemd/timesyncd.conf", "/lib/systemd/systemd-timesyncd", "/usr/lib/systemd/systemd-timesyncd"} {
		if pathExists(fs.path(p)) {
			return "systemd-timesyncd", timesyncdServers(fs)
		}
	}
	return "", nil
}

func chronyServers(conf string) []string {
	var servers []string
	for _, line := range strings.Split(conf, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && (f[0] == "server" || f[0] == "pool") {
			servers = append(servers, f[1])
		}
	}
	return servers
}

// timesyncdServers reads NTP= from the main file and its drop-ins; the last
// one wins, as systemd applies them.
func timesyncdServers(fs netFS) []string {
	var servers []string
	files, _ := filepath.Glob(fs.path("/etc/systemd/timesyncd.conf.d/*.conf"))
	for _, p := range append([]string{fs.path("/etc/systemd/timesyncd.conf")}, files...) {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "NTP="); ok {
				servers = strings.Fields(v)
			}
		}
	}
	return servers
}

func collectDNS(e sysEnv) *pb.DNSInfo {
	d := &pb.DNSInfo{Servers: parseResolvConf(e.fs)}
	if b, err := os.ReadFile(e.fs.path("/etc/resolv.conf")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && (f[0] == "search" || f[0] == "domain") {
				d.Search = append(d.Search, f[1:]...)
			}
		}
	}
	link, _ := os.Readlink(e.fs.path("/etc/resolv.conf"))
	switch {
	case strings.Contains(link, "systemd/resolve") || pathExists(e.fs.path("/run/systemd/resolve/stub-resolv.conf")) && strings.Contains(link, "stub"):
		d.Resolver = "systemd-resolved"
	case strings.Contains(link, "NetworkManager") || pathExists(e.fs.path("/run/NetworkManager")):
		d.Resolver = "networkmanager"
	default:
		d.Resolver = "static"
	}
	return d
}

// runLongCommand runs a command that may take minutes (a new filesystem on a big disk) and returns its output,
// error messages included. It is bounded by the context it is given.
func runLongCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if len(out) > maxCmdOutput {
		out = out[:maxCmdOutput]
	}
	return out, err
}
