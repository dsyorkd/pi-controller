package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Formatting a disk cannot be undone. It is therefore not one of the changes that roll back: the plan lists
// everything that would be destroyed, a disk that anything uses is refused, and the request has to repeat the
// disk's name and the serial number it was shown. The serial number and the whole plan are read again right
// before the first command that writes.

var formatTypes = []string{"ext4", "xfs", "btrfs"}

var (
	reFormatDevice = regexp.MustCompile(`^/dev/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	reFormatLabel  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,11})?$`)
)

// formatAllowLoop lets a loop device be formatted. It is only set by tests that made the loop device
// themselves: on a node a loop device is a mounted image or a snap, never a disk to erase.
var formatAllowLoop = false

// formatWait bounds the erase and the new filesystem; a variable for tests.
var formatWait = 10 * time.Minute

// restartPending says which restart (reboot or shutdown) is about to start, or "". The restart code sets it, so
// a disk is not erased while the node is about to go down in the middle of it.
var restartPending = func() string { return "" }

// formattingNow is the disk being erased right now, or "".
func formattingNow() string {
	formatMu.Lock()
	defer formatMu.Unlock()
	return formatting
}

var formatMu sync.Mutex // one erase at a time
var formatting string   // the disk being erased, while formatMu is held by one

// Partition types that mean the disk holds the system: an EFI system partition, a BIOS boot partition, an
// extended boot loader partition, and the root partitions of x86-64 and arm64.
var systemPartTypes = map[string]string{
	"c12a7328-f81f-11d2-ba4b-00a0c93ec93b": "an EFI system partition",
	"21686148-6449-6e6f-744e-656564454649": "a BIOS boot partition",
	"bc13c2ff-59e6-4262-a352-b275fd6f7172": "a boot loader partition",
	"4f68bce3-e8cd-4db1-96e7-fbcaf984b709": "a Linux root partition",
	"b921b045-1df0-41c3-af44-4c6f280d3fae": "a Linux root partition",
}

// A disk that carries any of these is part of something larger, or holds a volume manager's data.
var memberFstypes = map[string]string{
	"LVM2_member":       "an LVM volume group",
	"linux_raid_member": "a RAID array",
	"isw_raid_member":   "a RAID array",
	"ddf_raid_member":   "a RAID array",
	"zfs_member":        "a ZFS pool",
	"crypto_LUKS":       "an encrypted volume",
	"bcache":            "a bcache cache",
}

var systemFolders = map[string]bool{
	"/": true, "/boot": true, "/boot/efi": true, "/boot/firmware": true, "/efi": true, "/usr": true, "/var": true,
	"/etc": true, "/home": true, "/opt": true, "/srv": true, "/nix": true, "/var/lib": true,
}

type fmtNode struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Type       string    `json:"type"`
	Size       flexInt   `json:"size"`
	Model      string    `json:"model"`
	Serial     string    `json:"serial"`
	Wwn        string    `json:"wwn"`
	Fstype     string    `json:"fstype"`
	Label      string    `json:"label"`
	UUID       string    `json:"uuid"`
	PartUUID   string    `json:"partuuid"`
	PartLabel  string    `json:"partlabel"`
	PartType   string    `json:"parttype"`
	Mountpoint string    `json:"mountpoint"`
	RO         flexBool  `json:"ro"`
	RM         flexBool  `json:"rm"`
	Tran       string    `json:"tran"`
	PtType     string    `json:"-"` // the kind of partition table, from blkid
	PtUUID     string    `json:"-"` // the partition table's own id, from blkid
	ProbeErr   string    `json:"-"` // why blkid could not read this device, where it could not
	Children   []fmtNode `json:"children"`
}

// readFormatDisk asks lsblk about one device and everything on it.
func readFormatDisk(ctx context.Context, e sysEnv, dev string) (*fmtNode, error) {
	out, err := e.run(ctx, "lsblk", "--json", "--bytes", "--output",
		"NAME,PATH,TYPE,SIZE,MODEL,SERIAL,WWN,FSTYPE,LABEL,UUID,PARTUUID,PARTLABEL,PARTTYPE,MOUNTPOINT,RO,RM,TRAN", dev)
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("lsblk %s: %w", dev, err)
	}
	var doc struct {
		Blockdevices []fmtNode `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("read lsblk output: %w", err)
	}
	if len(doc.Blockdevices) != 1 {
		return nil, fmt.Errorf("lsblk did not describe exactly one device for %s", dev)
	}
	n := doc.Blockdevices[0]
	n.Model, n.Serial, n.Wwn = strings.TrimSpace(n.Model), strings.TrimSpace(n.Serial), strings.TrimSpace(n.Wwn)
	probeFmt(ctx, e, &n)
	return &n, nil
}

// probeFmt reads signatures straight from the devices with blkid's low-level probe, and fills in what lsblk did
// not say. lsblk takes filesystems, labels and partition types from udev's database, which is missing in a
// container and while udev is still starting; without this a disk with data on it would look empty.
func probeFmt(ctx context.Context, e sysEnv, d *fmtNode) {
	if !e.has("blkid") {
		return
	}
	walkFmt(d, func(n *fmtNode) {
		if n.Path == "" {
			return
		}
		out, err := e.run(ctx, "blkid", "-p", "-o", "export", n.Path)
		if err != nil && !blkidFoundNothing(err) {
			n.ProbeErr = fmt.Sprintf("blkid could not read %s (%v)", n.Path, err)
		}
		kv := map[string]string{}
		for _, l := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
				kv[k] = v
			}
		}
		fill := func(dst *string, key string) {
			if *dst == "" {
				*dst = kv[key]
			}
		}
		fill(&n.Fstype, "TYPE")
		fill(&n.Label, "LABEL")
		fill(&n.UUID, "UUID")
		fill(&n.PartType, "PART_ENTRY_TYPE")
		fill(&n.PartUUID, "PART_ENTRY_UUID")
		fill(&n.PartLabel, "PART_ENTRY_NAME")
		if n == d && n.PtType == "" {
			n.PtType = kv["PTTYPE"]
		}
		if n == d {
			n.PtUUID = kv["PTUUID"]
		}
	})
}

// blkidFoundNothing is blkid's exit status 2: it looked and the device holds no signature. Any other failure
// means it did not look.
func blkidFoundNothing(err error) bool { return exitCode(err) == 2 }

// exitCode is the exit status a command ended with, or -1 where it did not run to an end.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if n, ok := strings.CutPrefix(err.Error(), "exit status "); ok {
		if c, perr := strconv.Atoi(n); perr == nil {
			return c
		}
	}
	return -1
}

// walkFmt visits n and everything below it.
func walkFmt(n *fmtNode, f func(*fmtNode)) {
	f(n)
	for i := range n.Children {
		walkFmt(&n.Children[i], f)
	}
}

func fmtSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// describeFmt says what one device holds, in words a person can check against what they expect.
func describeFmt(n *fmtNode) string {
	parts := []string{n.Name}
	switch {
	case n.Fstype != "" && n.Label != "":
		parts = append(parts, fmt.Sprintf("%s %q", n.Fstype, n.Label))
	case n.Fstype != "":
		parts = append(parts, n.Fstype)
	case n.Type == "part":
		parts = append(parts, "a partition with no filesystem")
	}
	if n.PartLabel != "" {
		parts = append(parts, "named "+n.PartLabel)
	}
	if n.Size > 0 {
		parts = append(parts, fmtSize(int64(n.Size)))
	}
	if n.Mountpoint != "" {
		parts = append(parts, "mounted at "+n.Mountpoint)
	}
	return strings.Join(parts, ", ")
}

// identityIDs are the ids that tell one disk from another that looks the same: the partition table's id, and every
// partition's and filesystem's. They are sorted so the same disk always gives the same list.
func identityIDs(d *fmtNode) []string {
	var ids []string
	walkFmt(d, func(n *fmtNode) {
		if n.PtUUID != "" {
			ids = append(ids, "partition table id "+n.PtUUID)
		}
		if n.PartUUID != "" {
			ids = append(ids, n.Name+" partition id "+n.PartUUID)
		}
		if n.UUID != "" {
			ids = append(ids, n.Name+" filesystem id "+n.UUID)
		}
	})
	sort.Strings(ids)
	return ids
}

// sameDisk says whether d is the disk the plan described: the same serial, world-wide name, size and ids.
func sameDisk(p *pb.FormatPlan, d *fmtNode) bool {
	return d.Serial == p.Serial && d.Wwn == p.Wwn && int64(d.Size) == p.SizeBytes && strings.Join(identityIDs(d), "\n") == strings.Join(p.Ids, "\n")
}

// diskIdentifiers are the ways /etc/fstab or /proc/mounts can name a device on the disk.
func diskIdentifiers(e sysEnv, d *fmtNode) map[string]string {
	ids := map[string]string{}
	add := func(k, v, who string) {
		if v != "" {
			ids[k+v] = who
		}
	}
	walkFmt(d, func(n *fmtNode) {
		add("", n.Path, n.Name)
		add("UUID=", n.UUID, n.Name)
		add("LABEL=", n.Label, n.Name)
		add("PARTUUID=", n.PartUUID, n.Name)
		add("PARTLABEL=", n.PartLabel, n.Name)
		if n.Path != "" {
			if real, err := filepath.EvalSymlinks(e.fs.path(n.Path)); err == nil {
				add("", strings.TrimPrefix(real, strings.TrimSuffix(e.fs.root, "/")), n.Name)
			}
		}
	})
	return ids
}

// whichDevice resolves a source (/dev/disk/by-uuid/..., UUID=...) to the disk's own names where it is one.
func whichDevice(e sysEnv, ids map[string]string, src string) string {
	if who, ok := ids[src]; ok {
		return who
	}
	if strings.HasPrefix(src, "/dev/") {
		if real, err := filepath.EvalSymlinks(e.fs.path(src)); err == nil {
			if who, ok := ids[strings.TrimPrefix(real, strings.TrimSuffix(e.fs.root, "/"))]; ok {
				return who
			}
		}
	}
	return ""
}

// formatRefusals says everything that makes the disk one that must not be erased from here. All reasons are
// listed, so the person can see the whole picture at once.
func formatRefusals(ctx context.Context, e sysEnv, d *fmtNode, self string) []string {
	var r []string
	add := func(s string) { r = append(r, s) }
	switch {
	case d.Type == "loop" && formatAllowLoop:
	case d.Type != "disk":
		add(fmt.Sprintf("%s is a %s, not a whole disk. Only a whole disk is formatted from here", d.Path, d.Type))
	}
	if d.Size <= 0 {
		add("the disk reports no size (a card reader with no card in it, or a disk that went away)")
	}
	if d.RO {
		add("the disk is read-only")
	}
	if k := sharedKind(e, d.Path); k != "" {
		add("this is a " + k + ", reached over the network and possibly used by other machines; it is never formatted from here")
	} else if t := strings.ToLower(d.Tran); t == "iscsi" || t == "fc" || t == "nbd" {
		add("the disk is attached over the network (" + t + "); it is never formatted from here")
	}
	ids := diskIdentifiers(e, d)

	// Mounted anywhere, or used as swap.
	said := map[string]bool{}
	walkFmt(d, func(n *fmtNode) {
		if n.Mountpoint == "" {
			return
		}
		said[n.Name] = true
		why := fmt.Sprintf("%s is in use at %s", n.Name, n.Mountpoint)
		switch {
		case n.Mountpoint == "[SWAP]":
			why = fmt.Sprintf("%s is used as swap", n.Name)
		case systemFolders[n.Mountpoint]:
			why = fmt.Sprintf("%s holds system or boot files (it is mounted at %s)", n.Name, n.Mountpoint)
		default:
			if by := inUseBy(ctx, e, n.Mountpoint, n.Path); by != "" {
				why += ": " + by
			}
		}
		add(why)
	})
	if ms, err := parseMounts(e.fs); err != nil {
		add(fmt.Sprintf("could not read /proc/self/mounts (%v), so whether anything is mounted from this disk was not checked", err))
	} else {
		for _, m := range ms {
			if who := whichDevice(e, ids, m.source); who != "" && !said[who] {
				add(fmt.Sprintf("%s is mounted at %s", who, m.target))
			}
		}
	}
	if b, err := os.ReadFile(e.fs.path("/proc/swaps")); err != nil {
		add(fmt.Sprintf("could not read /proc/swaps (%v), so whether this disk is used as swap was not checked", err))
	} else if swaps := strings.Split(strings.TrimRight(string(b), "\n"), "\n"); len(swaps) > 1 {
		for _, l := range swaps[1:] {
			if f := strings.Fields(l); len(f) > 0 {
				if who := whichDevice(e, ids, unescapeMount(f[0])); who != "" {
					add(fmt.Sprintf("%s is used as swap", who))
				}
			}
		}
	}

	// A boot or system mark, a volume manager, or a stack of devices on top.
	walkFmt(d, func(n *fmtNode) {
		if why := systemPartTypes[strings.ToLower(n.PartType)]; why != "" {
			add(fmt.Sprintf("%s is %s: the node's boot or system files may be here", n.Name, why))
		}
		switch strings.ToLower(n.Label) {
		case "bootfs", "rootfs", "efi", "esp", "boot":
			if n.Type == "part" {
				add(fmt.Sprintf("%s is labelled %q, which is how a boot or system partition is named", n.Name, n.Label))
			}
		}
		if why := memberFstypes[n.Fstype]; why != "" {
			add(fmt.Sprintf("%s belongs to %s", n.Name, why))
		}
		switch n.Type {
		case "lvm", "crypt", "dm", "mpath":
			add(fmt.Sprintf("%s is a %s volume built on this disk", n.Name, n.Type))
		default:
			if strings.HasPrefix(n.Type, "raid") {
				add(fmt.Sprintf("%s is part of a RAID array", n.Name))
			}
		}
		if n.ProbeErr != "" {
			add(n.ProbeErr + ", so what is on it was not checked")
		}
		if procs, why := openOnDevice(ctx, e, n.Path); why != "" {
			add(why)
		} else if len(procs) > 0 {
			add(fmt.Sprintf("%s is open in %s", n.Name, strings.Join(procs, ", ")))
		}
		h, herr := holdersChecked(e, n.Path)
		switch {
		case herr != nil:
			add(fmt.Sprintf("could not read what holds %s (%v), so whether another device is built on it was not checked", n.Name, herr))
		case h != "" && n != d:
			add(fmt.Sprintf("%s is in use by %s", n.Name, h))
		case h != "":
			add(fmt.Sprintf("the disk is in use by %s", h))
		}
	})

	// Listed in /etc/fstab: erasing it would leave a line that stops the node from starting cleanly.
	files, ferr := fstabFiles(e)
	if ferr != nil {
		add(fmt.Sprintf("could not read /etc/fstab.d (%v), so whether this disk is listed there was not checked", ferr))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue // no fstab at all is normal
		}
		if err != nil {
			add(fmt.Sprintf("could not read %s (%v), so whether this disk is listed there was not checked", strings.TrimPrefix(f, strings.TrimSuffix(e.fs.root, "/")), err))
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			fl := strings.Fields(strings.SplitN(l, "#", 2)[0])
			if len(fl) < 2 {
				continue
			}
			if who := whichDevice(e, ids, fl[0]); who != "" {
				add(fmt.Sprintf("%s is listed in %s (%s); remove that line first", who, strings.TrimPrefix(f, strings.TrimSuffix(e.fs.root, "/")), fl[1]))
			}
		}
	}

	// A disk with no serial, no world-wide name and no ids cannot be told from a twin of itself.
	if d.Serial == "" && d.Wwn == "" && len(identityIDs(d)) == 0 {
		if why := lookAlikeRefusal(ctx, e, d); why != "" {
			add(why)
		}
	}

	// Another erase, or a restart, in progress.
	formatMu.Lock()
	busy := formatting
	formatMu.Unlock()
	if busy != "" && busy != self {
		add("another disk is being formatted right now (" + busy + ")")
	}
	if pending := restartPending(); pending != "" {
		add("a " + pending + " of this node is about to start")
	}
	if msg := settingsChangeBusy(); msg != "" {
		add(msg)
	}
	return dedupe(r)
}

// fstabFiles lists /etc/fstab and what is in /etc/fstab.d. A folder that is there but cannot be read is an error;
// one that is not there is normal.
// lookAlikeRefusal is the reason a disk that cannot be recognised is refused, or "" when it is the only one like
// it that is attached.
func lookAlikeRefusal(ctx context.Context, e sysEnv, d *fmtNode) string {
	out, err := e.run(ctx, "lsblk", "--json", "--bytes", "--nodeps", "--output", "NAME,PATH,TYPE,SIZE,MODEL,SERIAL,WWN")
	if err != nil && len(out) == 0 {
		return fmt.Sprintf("the disk has no serial number or other id, and the list of disks could not be read (%v) to see whether another one looks the same", err)
	}
	var doc struct {
		Blockdevices []fmtNode `json:"blockdevices"`
	}
	if jerr := json.Unmarshal(out, &doc); jerr != nil {
		return fmt.Sprintf("the disk has no serial number or other id, and the list of disks could not be understood (%v) to see whether another one looks the same", jerr)
	}
	for _, o := range doc.Blockdevices {
		if o.Path != d.Path && o.Type == d.Type && o.Size == d.Size && strings.TrimSpace(o.Model) == d.Model && strings.TrimSpace(o.Serial) == "" && strings.TrimSpace(o.Wwn) == "" {
			return fmt.Sprintf("the disk has no serial number or other id, and %s looks exactly the same (same model and size), so the two cannot be told apart; unplug one first", o.Path)
		}
	}
	return ""
}

func fstabFiles(e sysEnv) ([]string, error) {
	out := []string{e.fs.path("/etc/fstab")}
	ents, err := os.ReadDir(e.fs.path("/etc/fstab.d"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	for _, ent := range ents {
		out = append(out, e.fs.path("/etc/fstab.d/"+ent.Name()))
	}
	return out, nil
}

// holdersChecked is holders, but says when it could not look: a device that something is built on must not
// look free just because its sysfs folder could not be read.
func holdersChecked(e sysEnv, dev string) (string, error) {
	name := path.Base(dev)
	if real, err := filepath.EvalSymlinks(e.fs.path(dev)); err == nil && strings.HasPrefix(path.Base(real), "dm-") {
		name = path.Base(real)
	}
	ents, err := os.ReadDir(e.fs.path("/sys/class/block/" + name + "/holders"))
	if err != nil {
		return "", err
	}
	var names []string
	for _, ent := range ents {
		names = append(names, ent.Name())
	}
	return strings.Join(names, ", "), nil
}

// openOnDevice names the processes that have a device itself open (a virtual machine or a container using the
// raw disk, a dd, a database on a raw partition), which neither the mount table nor holders show. The second
// result says why it could not be checked.
func openOnDevice(ctx context.Context, e sysEnv, dev string) (procs []string, unchecked string) {
	if !e.has("fuser") {
		return nil, "fuser (the psmisc package) is not installed, so whether a program has the disk open was not checked"
	}
	cctx, cancel := context.WithTimeout(ctx, fuserWait)
	defer cancel()
	out, err := e.run(cctx, "fuser", dev)
	if cctx.Err() != nil {
		return nil, "fuser did not answer in time, so whether a program has the disk open was not checked"
	}
	if err != nil && len(strings.TrimSpace(string(out))) == 0 {
		if exitCode(err) != 1 {
			return nil, fmt.Sprintf("fuser failed (%v), so whether a program has the disk open was not checked", err)
		}
		return nil, "" // exit 1: nothing has it open
	}
	for _, f := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(strings.TrimRight(f, "cefFrmk")); err == nil {
			name := "a process"
			if b, err := os.ReadFile(e.fs.path("/proc/" + strconv.Itoa(pid) + "/comm")); err == nil {
				name = strings.TrimSpace(string(b))
			}
			procs = append(procs, fmt.Sprintf("%s (pid %d)", name, pid))
		}
	}
	return procs, ""
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func availableFormats(e sysEnv) []string {
	var out []string
	for _, t := range formatTypes {
		if e.has("mkfs." + t) {
			out = append(out, t)
		}
	}
	return out
}

func formatDigest(p *pb.FormatPlan) string {
	h := sha256.New()
	field := func(s string) { fmt.Fprintf(h, "%d:%s\n", len(s), s) }
	for _, s := range []string{p.Device, p.Name, p.Type, fmt.Sprint(p.SizeBytes), p.Model, p.Serial, p.Wwn, p.Transport, p.Fstype, p.Label} {
		field(s)
	}
	for _, s := range p.Contents {
		field("c:" + s)
	}
	for _, s := range p.Ids {
		field("i:" + s)
	}
	for _, s := range p.Refusals {
		field("r:" + s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// planFormat reads the disk and says what formatting it would destroy, and whether it may be done.
func planFormat(ctx context.Context, e sysEnv, req *pb.FormatRequest) (*pb.FormatPlan, error) {
	return planFormatFor(ctx, e, req, "")
}

// planFormatFor is planFormat for the erase that holds the lock on self, which is not "another" erase.
func planFormatFor(ctx context.Context, e sysEnv, req *pb.FormatRequest, self string) (*pb.FormatPlan, error) {
	dev := req.GetDevice()
	if !reFormatDevice.MatchString(dev) || strings.Contains(dev, "..") {
		return nil, status.Error(codes.InvalidArgument, "the device must be a name such as /dev/sdb")
	}
	if !contains(formatTypes, req.GetFstype()) {
		return nil, status.Errorf(codes.InvalidArgument, "the filesystem must be one of %s", strings.Join(formatTypes, ", "))
	}
	if !reFormatLabel.MatchString(req.GetLabel()) {
		return nil, status.Error(codes.InvalidArgument, "a label is up to 12 letters, digits, dots, dashes and underscores")
	}
	p := &pb.FormatPlan{Device: dev, Name: path.Base(dev), Fstype: req.GetFstype(), Label: req.GetLabel(), AvailableFstypes: availableFormats(e)}
	var refusals []string
	switch {
	case !e.has("lsblk"):
		return nil, status.Error(codes.FailedPrecondition, "lsblk is not installed, so the disk cannot be read")
	case !e.has("blkid"):
		refusals = append(refusals, "blkid is not installed, so what is on the disk cannot be checked")
	case !e.has("wipefs"):
		refusals = append(refusals, "wipefs is not installed, so the disk's old signatures cannot be cleared")
	}
	d, err := readFormatDisk(ctx, e, dev)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	p.Device, p.Name, p.Type = d.Path, d.Name, d.Type
	if p.Device == "" {
		p.Device = dev
	}
	p.SizeBytes, p.Model, p.Serial, p.Wwn, p.Transport, p.Removable = int64(d.Size), d.Model, d.Serial, d.Wwn, d.Tran, bool(d.RM)
	if p.Serial == "" {
		p.IdentityNote = "this disk reports no serial number, so it is recognised by its model, size and contents only"
		if p.Wwn != "" {
			p.IdentityNote = "this disk reports no serial number; its world-wide name is used instead"
		}
	}
	p.Ids = identityIDs(d)
	walkFmt(d, func(n *fmtNode) {
		if n != d {
			p.Contents = append(p.Contents, describeFmt(n))
		}
	})
	if d.PtType != "" {
		p.Contents = append([]string{"a " + d.PtType + " partition table"}, p.Contents...)
	}
	if len(p.Contents) == 0 {
		if d.Fstype != "" {
			p.Contents = append(p.Contents, fmt.Sprintf("a filesystem (%s) straight on the disk", d.Fstype))
		} else {
			p.Contents = append(p.Contents, "no partitions or filesystem that lsblk can see")
		}
	}
	if !contains(p.AvailableFstypes, req.GetFstype()) {
		refusals = append(refusals, "mkfs."+req.GetFstype()+" is not installed")
	}
	p.Refusals = dedupe(append(refusals, formatRefusals(ctx, e, d, self)...))
	sort.Strings(p.Refusals)
	p.Digest = formatDigest(p)
	return p, nil
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// runWide runs a command that may take minutes and returns what it printed, errors included.
func (e sysEnv) runWide(ctx context.Context, name string, args ...string) ([]byte, error) {
	if e.runLong != nil {
		return e.runLong(ctx, name, args...)
	}
	return e.run(ctx, name, args...)
}

// applyFormat checks the request against a fresh plan, reads the disk once more right before the first command
// that writes, and then erases it and makes the filesystem.
func applyFormat(ctx context.Context, e sysEnv, req *pb.FormatRequest) (*pb.FormatResult, error) {
	p, err := planFormat(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if len(p.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "this disk is not formatted: "+strings.Join(p.Refusals, "; "))
	}
	if req.GetConfirmName() != p.Name {
		return nil, status.Errorf(codes.InvalidArgument, "type the disk's name (%s) to confirm", p.Name)
	}
	if req.GetSerial() != p.Serial || req.GetWwn() != p.Wwn {
		return nil, status.Error(codes.FailedPrecondition, "the disk's serial number or world-wide name is not the one you were shown, so it may be a different disk; read the plan again")
	}
	if req.GetPlanDigest() != p.Digest {
		return nil, status.Error(codes.FailedPrecondition, "the disk or the node changed since you looked, read the plan again")
	}
	// One lock for a format, a partition change and a settings change: none starts while another runs or waits.
	releaseDisk, busyDisk := diskWorkStart("formatting " + p.Device)
	if busyDisk != "" {
		return nil, status.Error(codes.FailedPrecondition, busyDisk+" is running right now; wait for it to finish")
	}
	defer releaseDisk()
	if msg := settingsChangeBusy(); msg != "" {
		return nil, status.Error(codes.FailedPrecondition, msg)
	}
	formatMu.Lock()
	if formatting != "" {
		formatMu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "another disk is being formatted right now ("+formatting+")")
	}
	formatting = p.Device
	formatMu.Unlock()
	release := func() { formatMu.Lock(); formatting = ""; formatMu.Unlock() }
	defer release()

	// Right before the first write: the same disk (serial, size, model, contents) and still nothing uses it.
	again, err := planFormatFor(ctx, e, req, p.Device)
	if err != nil {
		return nil, err
	}
	if again.Serial != req.GetSerial() || again.Wwn != req.GetWwn() || again.Digest != p.Digest || len(again.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "the disk changed just before it would have been erased, so nothing was written; read the plan again")
	}

	wctx, cancel := context.WithTimeout(ctx, formatWait)
	defer cancel()
	res := &pb.FormatResult{Device: p.Device, Fstype: p.Fstype, Label: p.Label}
	step := func(name string, args ...string) error {
		res.Steps = append(res.Steps, name+" "+strings.Join(args, " "))
		out, err := e.runWide(wctx, name, args...)
		if err != nil {
			return status.Errorf(codes.Internal, "%s failed (%v): %s. The disk may be half erased; read it again before using it. Steps taken: %s",
				name, err, strings.TrimSpace(firstLine(string(out), nil)), strings.Join(res.Steps, ", "))
		}
		return nil
	}
	d, err := readFormatDisk(ctx, e, p.Device)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// The list the erase works from must be the disk that was planned, not whatever has taken its name since.
	mounted := ""
	walkFmt(d, func(n *fmtNode) {
		if n.Mountpoint != "" {
			mounted = n.Name
		}
	})
	if !sameDisk(p, d) || mounted != "" {
		return nil, status.Error(codes.FailedPrecondition, "the disk changed just before it would have been erased, so nothing was written; read the plan again")
	}
	var kids []string
	walkFmt(d, func(n *fmtNode) {
		if n != d && n.Path != "" {
			kids = append(kids, n.Path)
		}
	})
	// The partitions' own signatures first, then the disk's (which removes the partition table).
	for _, k := range kids {
		if err := step("wipefs", "--all", k); err != nil {
			return res, err
		}
	}
	if err := step("wipefs", "--all", p.Device); err != nil {
		return res, err
	}
	if e.has("partprobe") {
		_ = step("partprobe", p.Device)
	}
	mk := []string{"mkfs." + p.Fstype}
	if p.Label != "" {
		mk = append(mk, "-L", p.Label)
	}
	if err := step(mk[0], append(mk[1:], p.Device)...); err != nil {
		return res, err
	}
	if e.has("udevadm") {
		_ = step("udevadm", "settle", "--timeout=20")
	}
	after, err := readFormatDisk(ctx, e, p.Device)
	if err != nil || after.Fstype != p.Fstype || after.Label != p.Label {
		return res, status.Errorf(codes.Internal, "the disk was formatted, but reading it back did not show %s with the label %q; check it before using it", p.Fstype, p.Label)
	}
	res.Uuid = after.UUID
	return res, nil
}

// PlanFormat says what formatting a disk would destroy and whether it is allowed.
func (s *AgentService) PlanFormat(ctx context.Context, req *pb.FormatRequest) (*pb.FormatPlan, error) {
	return planFormat(ctx, realSysEnv(), req)
}

// ApplyFormat erases a disk and makes a new filesystem on it.
func (s *AgentService) ApplyFormat(ctx context.Context, req *pb.FormatRequest) (*pb.FormatResult, error) {
	return applyFormat(ctx, realSysEnv(), req)
}
