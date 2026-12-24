package agent

import (
	"context"
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	changeKindMount = "mount"
	fstabPath       = "/etc/fstab"
	mountCmd        = "mount"
	umountCmd       = "umount"
	baseMountOpts   = "nosuid,nodev" // a disk plugged into a node is not trusted to carry programs or device files
	fstabExtraOpts  = "nofail,x-systemd.device-timeout=10"
)

// mountRoots are the only places a new mount may go.
var mountRoots = []string{"/mnt/", "/media/"}

// neverUnmount are mounts a node needs to run, to be reached or to keep its
// cluster; an unmount of one of them, or of anything that holds them, is refused.
var neverUnmount = []string{"/", "/boot", "/boot/firmware", "/usr", "/var", "/etc", "/home", "/tmp", "/run", "/proc", "/sys", "/dev"}

// neverUnmountUnder are directories the agent and K3s keep their data in.
var neverUnmountUnder = []string{"/var/lib/pi-agent", "/var/lib/rancher", "/var/lib/kubelet", "/var/lib/containerd", "/var/lib/docker", "/run/", "/sys/", "/proc/", "/dev/"}

var noMountFS = map[string]bool{"": true, "swap": true, "LVM2_member": true, "crypto_LUKS": true, "linux_raid_member": true, "zfs_member": true, "isw_raid_member": true, "bcache": true}

type mountChange struct{}

type mountWanted struct {
	Action      string // mount or unmount
	Device      string
	Mountpoint  string
	Persist     bool
	ReadOnly    bool
	AllowShared bool
}

var mountpointChars = regexp.MustCompile(`^[A-Za-z0-9._/+@=,-]+$`)

// cleanMountpoint accepts a plain absolute path.
func cleanMountpoint(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || len(p) > 200 || !mountpointChars.MatchString(p) || path.Clean(p) != strings.TrimSuffix(p, "/") && path.Clean(p) != p {
		return "", status.Error(codes.InvalidArgument, "give a plain absolute path for the mount point (letters, digits and . _ - + @ = , /)")
	}
	return path.Clean(p), nil
}

func cleanMount(c *pb.SystemChange) (mountWanted, error) {
	w := mountWanted{Action: c.GetStorageAction(), Persist: c.GetPersist(), ReadOnly: c.GetReadOnly(), AllowShared: c.GetAllowShared()}
	mp, err := cleanMountpoint(c.GetMountpoint())
	if err != nil {
		return w, err
	}
	w.Mountpoint = mp
	switch w.Action {
	case "mount":
		ok := false
		for _, r := range mountRoots {
			rest := strings.TrimPrefix(mp, r)
			ok = ok || strings.HasPrefix(mp, r) && rest != "" && !strings.Contains(rest, "/")
		}
		if !ok {
			return w, status.Error(codes.InvalidArgument, "a new mount goes in a folder directly under /mnt or /media, for example /mnt/data")
		}
		w.Device = strings.TrimSpace(c.GetDevice())
		if !strings.HasPrefix(w.Device, "/dev/") || strings.ContainsAny(w.Device, " \t\n\\;&|$`'\"") || path.Clean(w.Device) != w.Device {
			return w, status.Error(codes.InvalidArgument, "give the device as a path such as /dev/sda1")
		}
	case "unmount":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "mount" or "unmount"`)
	}
	return w, nil
}

func flattenDevs(devs []*pb.BlockDeviceInfo, into map[string]*pb.BlockDeviceInfo) {
	for _, d := range devs {
		into[d.Path] = d
		flattenDevs(d.Children, into)
	}
}

func mountedAt(ms []mountEntry, target string) *mountEntry {
	for i := range ms {
		if ms[i].target == target {
			return &ms[i]
		}
	}
	return nil
}

// protectedTarget says why a mount must not be unmounted from here, or "".
func protectedTarget(target string) string {
	for _, p := range neverUnmount {
		if target == p {
			return target + " is part of the system"
		}
	}
	for _, p := range neverUnmountUnder {
		if target == strings.TrimSuffix(p, "/") || strings.HasPrefix(target, strings.TrimSuffix(p, "/")+"/") {
			return target + " holds data the node or its cluster runs on"
		}
	}
	// A mount that contains one of those directories would take them with it.
	for _, p := range []string{"/var/lib/pi-agent", "/var/lib/rancher", "/etc/rancher"} {
		if strings.HasPrefix(p, target+"/") {
			return target + " holds " + p + ", which the node needs"
		}
	}
	return ""
}

// Partitions are named sda1 (sd, vd, hd, xvd disks) or nvme0n1p2 and mmcblk0p1 (a "p" before the number).
var (
	letterPart = regexp.MustCompile(`^(/dev/(?:sd|vd|hd|xvd)[a-z]+)\d+$`)
	pPart      = regexp.MustCompile(`^(.*\d)p\d+$`)
)

// wholeDisk is the whole disk's path for a partition's (sda1 -> sda, nvme0n1p2 -> nvme0n1).
func wholeDisk(dev string) string {
	if m := letterPart.FindStringSubmatch(dev); m != nil {
		return m[1]
	}
	if m := pPart.FindStringSubmatch(dev); m != nil {
		return m[1]
	}
	return dev
}

func (mountChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanMount(c)
	if err != nil {
		return nil, err
	}
	ms, err := parseMounts(e.fs)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "the node's mounts could not be read: %v", err)
	}
	if w.Action == "unmount" {
		return planUnmount(ctx, e, w, ms), nil
	}
	return planMount(ctx, e, w, ms), nil
}

func planUnmount(ctx context.Context, e sysEnv, w mountWanted, ms []mountEntry) *pb.SystemChangePlan {
	p := &pb.SystemChangePlan{Summary: "Unmount " + w.Mountpoint, After: "not mounted"}
	m := mountedAt(ms, w.Mountpoint)
	if m == nil {
		p.Refused = w.Mountpoint + " is not mounted"
		return p
	}
	p.Before = m.source + " (" + m.fstype + ") mounted at " + m.target
	if why := protectedTarget(w.Mountpoint); why != "" {
		p.Refused = why + ", so it is not unmounted from here"
		return p
	}
	if root := mountedAt(ms, "/"); root != nil && root.source == m.source {
		p.Refused = m.source + " also holds the root filesystem"
		return p
	}
	for _, o := range ms { // something mounted below it would be cut off with it
		if o.target != w.Mountpoint && strings.HasPrefix(o.target, w.Mountpoint+"/") {
			p.Refused = o.target + " is mounted inside it; unmount that first"
			return p
		}
	}
	if why := inUseBy(ctx, e, w.Mountpoint, m.source); why != "" {
		p.Refused = w.Mountpoint + " is in use: " + why
		return p
	}
	procs, unchecked := openFiles(ctx, e, w.Mountpoint)
	if len(procs) > 0 {
		p.Refused = "these have files open on " + w.Mountpoint + ": " + strings.Join(procs, ", ") + ". Stop them first"
		return p
	}
	if unchecked != "" {
		p.Warnings = append(p.Warnings, unchecked+". The unmount is never forced, so it fails and rolls back if something is using it.")
	}
	p.InFstab = fstabHas(e, w.Mountpoint)
	if p.InFstab && !w.Persist {
		p.Warnings = append(p.Warnings, w.Mountpoint+" has a line in "+fstabPath+", so it is mounted again at the next restart unless that line is taken out too.")
	}
	p.Steps = []string{"unmount " + w.Mountpoint + " (never forced: it stays mounted if something is using it)"}
	if w.Persist {
		p.Steps = append(p.Steps, "comment out its line in "+fstabPath+" so it is not mounted at boot")
	}
	if networkFS[m.fstype] {
		p.Warnings = append(p.Warnings, "This is a network share. Putting it back needs the same server and credentials; if the node mounted it with a password file or key, rolling back may not be able to remount it.")
	}
	p.Warnings = append(p.Warnings, "Anything that has files open on it, or expects it to be there, will fail until it is mounted again.")
	return p
}

func planMount(ctx context.Context, e sysEnv, w mountWanted, ms []mountEntry) *pb.SystemChangePlan {
	p := &pb.SystemChangePlan{Summary: "Mount " + w.Device + " at " + w.Mountpoint, Before: "not mounted"}
	p.After = w.Mountpoint + " (" + baseMountOpts + map[bool]string{true: ",ro", false: ""}[w.ReadOnly] + ")"
	devs, err := collectBlockDevices(ctx, e)
	if err != nil {
		p.Refused = "the node's disks could not be listed (" + err.Error() + ")"
		return p
	}
	all := map[string]*pb.BlockDeviceInfo{}
	flattenDevs(devs, all)
	d := all[w.Device]
	switch {
	case d == nil:
		p.Refused = w.Device + " is not a disk or partition on this node"
		return p
	case d.Type == "loop" || d.Type == "rom":
		p.Refused = w.Device + " is a " + d.Type + " device, which is not mounted from here"
		return p
	case noMountFS[d.Fstype]:
		p.Refused = w.Device + " has no filesystem to mount" + map[bool]string{true: "", false: " (it holds " + d.Fstype + ")"}[d.Fstype == ""] + ". Formatting is a separate step"
		return p
	}
	for _, m := range ms {
		if m.source == w.Device {
			p.Refused = w.Device + " is already mounted at " + m.target
			return p
		}
		if m.target == w.Mountpoint {
			p.Refused = w.Mountpoint + " already has something mounted on it"
			return p
		}
	}
	if root := mountedAt(ms, "/"); root != nil && strings.HasPrefix(root.source, "/dev/") && wholeDisk(root.source) == wholeDisk(w.Device) && len(d.Children) == 0 && d.Type == "disk" {
		p.Refused = w.Device + " is the disk the node boots from"
		return p
	}
	if err := checkMountFolder(e, w.Mountpoint); err != nil {
		p.Refused = err.Error()
		return p
	}
	if kind := sharedKind(e, w.Device); kind != "" {
		p.SharedKind = kind
		if !w.ReadOnly && !w.AllowShared {
			p.Refused = w.Device + " is an " + kind + " that other machines may use too. Writing to it from two machines can corrupt it. Mount it read only, or confirm that nothing else writes to it"
			return p
		}
		if !w.ReadOnly {
			p.Warnings = append(p.Warnings, "You confirmed that no other machine writes to this "+kind+". If one does, the filesystem can be corrupted.")
		}
	}
	if fi, err := os.Stat(e.fs.path(w.Mountpoint)); err == nil {
		if !fi.IsDir() {
			p.Refused = w.Mountpoint + " exists and is not a folder"
			return p
		}
		if ents, _ := os.ReadDir(e.fs.path(w.Mountpoint)); len(ents) > 0 {
			p.Refused = w.Mountpoint + " is a folder with files in it, which the mount would hide; pick an empty one"
			return p
		}
	}
	p.Steps = []string{"create " + w.Mountpoint + " if it is not there", "mount " + w.Device + " at " + w.Mountpoint + " with " + baseMountOpts + map[bool]string{true: ",ro", false: ""}[w.ReadOnly]}
	if w.Persist {
		if !e.has("blkid") || !e.has("findmnt") {
			p.Refused = "keeping the mount across restarts needs blkid and findmnt (util-linux), which this node lacks"
			return p
		}
		p.Steps = append(p.Steps, "add a line to "+fstabPath+" by UUID with nofail, checked with findmnt --verify")
	}
	p.Warnings = append(p.Warnings, "The filesystem is mounted as it is found; nothing is formatted or repaired.")
	return p
}

// fstabLine builds the line that mounts a filesystem by UUID without ever
// holding up the boot.
func fstabLine(uuid, mountpoint, fstype string, readOnly bool) string {
	opts := baseMountOpts
	if readOnly {
		opts += ",ro"
	}
	pass := "0" // only ext2, ext3 and ext4 are checked by fsck at boot
	if strings.HasPrefix(fstype, "ext") {
		pass = "2"
	}
	return fmt.Sprintf("UUID=%s %s %s %s,%s 0 %s", uuid, strings.ReplaceAll(mountpoint, " ", `\040`), fstype, opts, fstabExtraOpts, pass)
}

var findmntSummary = regexp.MustCompile(`(\d+) parse errors?, (\d+) errors?, (\d+) warnings?`)

// checkFstabLine runs findmnt --verify on a file holding only the new line,
// so a mistake in someone else's lines does not hold this one up, and a mistake
// in this one never reaches /etc/fstab.
func checkFstabLine(ctx context.Context, e sysEnv, line string) error {
	f, err := os.CreateTemp("", "pi-fstab-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(line + "\n"); err != nil {
		f.Close()
		return err
	}
	f.Close()
	out, _ := e.run(ctx, "findmnt", "--verify", "--tab-file", f.Name())
	m := findmntSummary.FindStringSubmatch(string(out))
	if m == nil {
		if strings.Contains(string(out), "Success") { // a clean file prints "Success, no errors or warnings."
			return nil
		}
		return fmt.Errorf("findmnt printed nothing that could be read")
	}
	parse, _ := strconv.Atoi(m[1])
	errs, _ := strconv.Atoi(m[2])
	if parse > 0 || errs > 0 {
		return fmt.Errorf("findmnt --verify found a problem with the line: %s", strings.Join(strings.Fields(string(out)), " "))
	}
	return nil
}

func fsInfo(ctx context.Context, e sysEnv, dev string) (uuid, fstype string) {
	if out, err := e.run(ctx, "blkid", "-s", "UUID", "-o", "value", dev); err == nil {
		uuid = strings.TrimSpace(string(out))
	}
	if out, err := e.run(ctx, "blkid", "-s", "TYPE", "-o", "value", dev); err == nil {
		fstype = strings.TrimSpace(string(out))
	}
	return
}

func (mountChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, _ := cleanMount(c)
	if w.Action == "unmount" {
		return applyUnmount(ctx, e, w, s)
	}
	return applyMount(ctx, e, w, s)
}

func applyMount(ctx context.Context, e sysEnv, w mountWanted, s *stepper) error {
	full := e.fs.path(w.Mountpoint)
	if _, err := os.Stat(full); os.IsNotExist(err) {
		if err := s.run(ctx, []string{"rmdir", w.Mountpoint}, "mkdir", "-p", w.Mountpoint); err != nil {
			return err
		}
	}
	if err := checkMountFolder(e, w.Mountpoint); err != nil { // again, now that it exists: nothing may have swapped it for a link
		return err
	}
	opts := baseMountOpts
	if w.ReadOnly {
		opts += ",ro"
	}
	if err := s.run(ctx, []string{umountCmd, w.Mountpoint}, mountCmd, "-o", opts, w.Device, w.Mountpoint); err != nil {
		return err
	}
	if !w.Persist {
		return nil
	}
	uuid, fstype := fsInfo(ctx, e, w.Device)
	if uuid == "" || fstype == "" {
		return fmt.Errorf("%s has no UUID or filesystem type that blkid can read, so it cannot be kept across restarts", w.Device)
	}
	line := fstabLine(uuid, w.Mountpoint, fstype, w.ReadOnly)
	if err := checkFstabLine(ctx, e, line); err != nil {
		return err
	}
	lines := readLines(e.fs.path(fstabPath))
	for _, l := range lines {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") && f[1] == strings.ReplaceAll(w.Mountpoint, " ", `\040`) {
			return fmt.Errorf("%s already has a line for %s", fstabPath, w.Mountpoint)
		}
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(fstabPath)); err == nil {
		mode = fi.Mode().Perm()
	}
	return s.writeFile(fstabPath, []byte(strings.TrimRight(strings.Join(append(lines, line), "\n"), "\n")+"\n"), mode)
}

func applyUnmount(ctx context.Context, e sysEnv, w mountWanted, s *stepper) error {
	ms, err := parseMounts(e.fs)
	if err != nil {
		return err
	}
	m := mountedAt(ms, w.Mountpoint)
	if m == nil {
		return fmt.Errorf("%s is not mounted", w.Mountpoint)
	}
	// Remounting from the same source with the options it had is what puts it back.
	remount := []string{mountCmd, "-t", m.fstype, "-o", m.options, m.source, m.target}
	if err := s.run(ctx, remount, umountCmd, w.Mountpoint); err != nil {
		return err
	}
	if !w.Persist {
		return nil
	}
	var out []string
	changed := false
	esc := strings.ReplaceAll(w.Mountpoint, " ", `\040`)
	for _, l := range readLines(e.fs.path(fstabPath)) {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") && f[1] == esc {
			out = append(out, "# removed by pi-controller (unmounted from the node page): "+l)
			changed = true
			continue
		}
		out = append(out, l)
	}
	if !changed {
		return nil
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(fstabPath)); err == nil {
		mode = fi.Mode().Perm()
	}
	return s.writeFile(fstabPath, []byte(strings.Join(out, "\n")+"\n"), mode)
}

func (mountChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, _ := cleanMount(c)
	ms, err := parseMounts(e.fs)
	if err != nil {
		return err
	}
	m := mountedAt(ms, w.Mountpoint)
	if w.Action == "unmount" {
		if m != nil {
			return fmt.Errorf("%s is still mounted", w.Mountpoint)
		}
		return nil
	}
	if m == nil || m.source != w.Device {
		return fmt.Errorf("%s is not mounted at %s", w.Device, w.Mountpoint)
	}
	if err := readMountedFolder(e.fs.path(w.Mountpoint)); err != nil {
		return fmt.Errorf("the mounted folder cannot be read: %w", err)
	}
	return nil
}

// fstabHas says whether /etc/fstab has an active line for a mount point.
func fstabHas(e sysEnv, mountpoint string) bool {
	esc := strings.ReplaceAll(mountpoint, " ", `\040`)
	for _, l := range readLines(e.fs.path(fstabPath)) {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") && f[1] == esc {
			return true
		}
	}
	return false
}
