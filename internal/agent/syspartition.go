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
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Partition changes that can be put back: add a partition in free space, rename one, set its type. Each one writes
// only a partition table entry. The table is saved before anything is written and is put back if the write fails
// or does not read back as planned. Deleting or growing a partition is not here.
//
// The disk holding / or /boot is never changed from here, nor a disk reached over the network, and the serial
// number, the world-wide name and the plan's digest must match what the person was shown.

// runInFunc runs a command with a script on its standard input and returns what it printed.
type runInFunc func(ctx context.Context, stdin string, name string, args ...string) ([]byte, error)

// runWithInput is the real runInFunc.
func runWithInput(ctx context.Context, stdin string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(stdin)
	out := &limitedBuffer{limit: maxCmdOutput, cancel: cancel}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	return out.buf.Bytes(), err
}

// partitionTableDir is where the table is saved before a change; a variable for tests, read under the test's root.
// keepSavedTables is how many saved tables are kept for each disk.
const keepSavedTables = 20

var partitionTableDir = "/var/lib/pi-agent/partition-tables"

const (
	partMiB        = int64(1 << 20)
	partMaxPrimary = 4
)

var (
	rePartLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,35}$`)
	rePartGUID  = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	rePartDos   = regexp.MustCompile(`^[0-9A-Fa-f]{1,2}$`)
)

// partTypeNames are the type names a person may use; each is the GUID for a GPT disk and the byte for a DOS disk.
var partTypeNames = map[string][2]string{
	"linux": {"0fc63daf-8483-4772-8e79-3d69d8477de4", "83"},
	"swap":  {"0657fd6d-a4ab-43c4-84e5-0933c84b4f4f", "82"},
	"data":  {"ebd0a0a2-b9e5-4433-87c0-68b6b72699c7", "07"},
}

// partTypeID turns what the request asked for into the id sfdisk takes for this kind of table, or says why not.
func partTypeID(table, want string) (string, error) {
	want = strings.TrimSpace(want)
	if v, ok := partTypeNames[strings.ToLower(want)]; ok {
		if table == "gpt" {
			return v[0], nil
		}
		return v[1], nil
	}
	switch {
	case table == "gpt" && rePartGUID.MatchString(want):
		return strings.ToLower(want), nil
	case table == "dos" && rePartDos.MatchString(want):
		return strings.ToLower(want), nil
	}
	if table == "gpt" {
		return "", fmt.Errorf("a type on a GPT disk is linux, swap, data or a type GUID such as 0fc63daf-8483-4772-8e79-3d69d8477de4")
	}
	return "", fmt.Errorf("a type on a DOS disk is linux, swap, data or a type byte such as 83")
}

// extendedDos says a DOS type byte is an extended partition.
func extendedDos(t string) bool {
	switch strings.ToLower(strings.TrimLeft(t, "0")) {
	case "5", "f", "85":
		return true
	}
	return false
}

// partDigest is a fingerprint of everything the plan said, so that a confirmation covers exactly that plan. What
// it covers includes names and types read from the disk, which whoever prepared the disk controls, so it is
// SHA-256 and not a short hash. It is a fingerprint of a plan, not a password: nothing here is secret. The refusals
// are not part of it: a plan with a refusal is turned down before the digest is ever compared, so a tick can never
// cover one.
func partDigest(p *pb.PartitionPlan, snapshot []string) string {
	h := sha256.New()
	field := func(s string) { fmt.Fprintf(h, "%d:%s\n", len(s), s) }
	for _, s := range []string{p.Action, p.Disk, p.Name, fmt.Sprint(p.DiskSizeBytes), p.Model, p.Serial, p.Wwn, p.Transport, p.Table,
		fmt.Sprint(p.StartBytes), fmt.Sprint(p.SizeBytes), p.Summary, p.Before, p.After} {
		field(s)
	}
	for _, s := range snapshot {
		field("t:" + s)
	}
	for _, s := range p.Ids {
		field("i:" + s)
	}
	for _, s := range p.Steps {
		field("s:" + s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// readSfdisk reads the partition table with sfdisk.
func readSfdisk(ctx context.Context, e sysEnv, dev string) (sfdiskDoc, error) {
	var doc sfdiskDoc
	out, err := e.run(ctx, "sfdisk", "--json", dev)
	if err != nil {
		return doc, fmt.Errorf("sfdisk could not read the partition table (%v)", err)
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return doc, fmt.Errorf("sfdisk's answer could not be understood")
	}
	return doc, nil
}

// partitionNode is the device name of partition n on a disk: /dev/sdb1, /dev/nvme0n1p1, /dev/mmcblk0p1.
func partitionNode(disk string, n int32) string {
	sep := ""
	if last := disk[len(disk)-1]; last >= '0' && last <= '9' {
		sep = "p"
	}
	return fmt.Sprintf("%s%s%d", disk, sep, n)
}

func (d sfdiskDoc) find(disk string, n int32) *sfdiskPart {
	want := partitionNode(disk, n)
	for i := range d.Table.Partitions {
		if d.Table.Partitions[i].Node == want {
			return &d.Table.Partitions[i]
		}
	}
	return nil
}

// snapshotTable lists the table's entries as plain lines, so a digest notices any change to them.
func snapshotTable(d sfdiskDoc) []string {
	out := []string{"label " + d.Table.Label + " id " + d.Table.ID}
	for _, p := range d.Table.Partitions {
		out = append(out, fmt.Sprintf("%s %d %d %s %s", p.Node, p.Start, p.Size, p.Type, p.Name))
	}
	return out
}

// systemDisk says why this disk holds the system, or "": the root file system rests on it, something on it is
// mounted at a system folder, or it carries a boot or root partition.
func systemDisk(e sysEnv, d *fmtNode) string {
	name := path.Base(d.Path)
	sc := newStorageContext(e)
	if sc.root[name] {
		return "the root file system is on this disk"
	}
	why := ""
	walkFmt(d, func(n *fmtNode) {
		switch {
		case why != "":
		case n.Mountpoint != "" && systemFolders[n.Mountpoint]:
			why = fmt.Sprintf("%s is mounted at %s", n.Name, n.Mountpoint)
		case systemPartTypes[strings.ToLower(n.PartType)] != "":
			why = fmt.Sprintf("%s is %s", n.Name, systemPartTypes[strings.ToLower(n.PartType)])
		case n.Type == "part" && (strings.EqualFold(n.Label, "bootfs") || strings.EqualFold(n.Label, "rootfs")):
			why = fmt.Sprintf("%s is labelled %q, which is how a boot or system partition is named", n.Name, n.Label)
		}
	})
	if why != "" {
		return "this disk holds the node's system (" + why + "), so its partitions are not changed from here"
	}
	return ""
}

// partitionRefusals says everything that makes the disk one that must not be changed from here.
func partitionRefusals(ctx context.Context, e sysEnv, d *fmtNode, self string) []string {
	var r []string
	add := func(s string) { r = append(r, s) }
	switch {
	case d.Type == "loop" && formatAllowLoop:
	case d.Type != "disk":
		add(fmt.Sprintf("%s is a %s, not a whole disk. Only a whole disk is changed from here", d.Path, d.Type))
	}
	if d.Size <= 0 {
		add("the disk reports no size")
	}
	if d.RO {
		add("the disk is read-only")
	}
	if k := sharedKind(e, d.Path); k != "" {
		add("this is a " + k + ", reached over the network and possibly used by other machines; it is never changed from here")
	} else if t := strings.ToLower(d.Tran); t == "iscsi" || t == "fc" || t == "nbd" {
		add("the disk is attached over the network (" + t + "); it is never changed from here")
	}
	if why := systemDisk(e, d); why != "" {
		add(why)
	}
	if _, err := parseMounts(e.fs); err != nil {
		add(fmt.Sprintf("could not read /proc/self/mounts (%v), so whether this is the system disk was not checked", err))
	}
	walkFmt(d, func(n *fmtNode) {
		if n.ProbeErr != "" {
			add(n.ProbeErr + ", so what is on it was not checked")
		}
	})
	if st := sysfsString(e, filepath.Join(sysBlockDir, path.Base(d.Path), "device"), "state"); st != "" && st != "running" {
		add("the device reports its state as " + st)
	}
	if busy := formattingNow(); busy != "" {
		add("a disk is being formatted right now (" + busy + ")")
	}
	if pending := restartPending(); pending != "" {
		add("a " + pending + " of this node is about to start")
	}
	if msg := settingsChangeBusy(); msg != "" {
		add(msg)
	}
	return dedupe(r)
}

func planPartition(ctx context.Context, e sysEnv, req *pb.PartitionRequest) (*pb.PartitionPlan, error) {
	dev := req.GetDisk()
	if !reFormatDevice.MatchString(dev) || strings.Contains(dev, "..") {
		return nil, status.Error(codes.InvalidArgument, "the disk must be a name such as /dev/sdb")
	}
	action := req.GetAction()
	if action != "add" && action != "label" && action != "type" && action != "grow" && action != "movebackup" && action != "delete" {
		return nil, status.Error(codes.InvalidArgument, "the action must be add, label, type, grow, movebackup or delete")
	}
	for _, b := range []string{"lsblk", "blkid", "sfdisk"} {
		if !e.has(b) {
			return nil, status.Error(codes.FailedPrecondition, b+" is not installed, so the disk cannot be read")
		}
	}
	d, err := readFormatDisk(ctx, e, dev)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	p := &pb.PartitionPlan{Action: action, Disk: d.Path, Name: d.Name, DiskSizeBytes: int64(d.Size), Model: d.Model, Serial: d.Serial,
		Wwn: d.Wwn, Transport: d.Tran, Ids: identityIDs(d)}
	if p.Disk == "" {
		p.Disk = dev
	}
	if d.Serial == "" {
		p.IdentityNote = "this disk reports no serial number, so it is recognised by its model, size and contents only"
		if d.Wwn != "" {
			p.IdentityNote = "this disk reports no serial number; its world-wide name is used instead"
		}
	}
	refusals := partitionRefusals(ctx, e, d, "")
	doc, err := readSfdisk(ctx, e, p.Disk)
	if err != nil {
		refusals = append(refusals, err.Error())
		return finishPartitionPlan(p, req, refusals, nil), nil
	}
	p.Table = doc.Table.Label
	snapshot := snapshotTable(doc)
	if p.Table != "gpt" && p.Table != "dos" {
		refusals = append(refusals, "the disk has no GPT or DOS partition table; a new table is made by formatting the disk")
		return finishPartitionPlan(p, req, refusals, snapshot), nil
	}
	sector := doc.Table.SectorSize
	if sector <= 0 {
		sector = 512
	}
	switch action {
	case "add":
		refusals = append(refusals, planAdd(p, req, doc, sector)...)
	case "label":
		refusals = append(refusals, planLabel(p, req, doc, sector, d)...)
	case "type":
		refusals = append(refusals, planType(p, req, doc, sector, d)...)
	case "delete":
		refusals = append(refusals, planDelete(p, req, doc, sector, d, e)...)
	case "movebackup":
		refusals = append(refusals, planMoveBackup(ctx, p, doc, sector, e)...)
	case "grow":
		refusals = append(refusals, planGrow(ctx, p, req, doc, sector, d, e)...)
	}
	inUse := ""
	walkFmt(d, func(n *fmtNode) {
		if n.Type == "part" && n.Mountpoint != "" && inUse == "" {
			inUse = n.Name
		}
	})
	if inUse != "" {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s on this disk is mounted: the table is written without asking the kernel to read it again, and the kernel is told of the change afterwards; what is mounted keeps working", inUse))
	}
	return finishPartitionPlan(p, req, refusals, snapshot), nil
}

func finishPartitionPlan(p *pb.PartitionPlan, req *pb.PartitionRequest, refusals, snapshot []string) *pb.PartitionPlan {
	// The fingerprint covers the plan as it was read, before the refusals (which it does not include) are set.
	p.Digest = partDigest(p, snapshot)
	sort.Strings(refusals)
	p.Refusals = dedupe(refusals)
	return p
}

// planAdd checks that the partition fits inside one free gap and says what would be written.
func planAdd(p *pb.PartitionPlan, req *pb.PartitionRequest, doc sfdiskDoc, sector int64) []string {
	var r []string
	if doc.Table.Label == "dos" {
		if len(doc.Table.Partitions) >= partMaxPrimary {
			return []string{"the disk already has four partitions, which is all a DOS table holds"}
		}
		for _, q := range doc.Table.Partitions {
			if extendedDos(q.Type) {
				return []string{"the disk has an extended partition; adding to a table like that is not done from here"}
			}
		}
		if req.GetLabel() != "" {
			r = append(r, "a DOS table has no partition names")
		}
	} else if req.GetLabel() != "" && !rePartLabel.MatchString(req.GetLabel()) {
		r = append(r, "a name is up to 36 letters, digits, spaces, dots, dashes and underscores")
	}
	typeID, err := partTypeID(doc.Table.Label, orDefault(req.GetTypeId(), "linux"))
	if err != nil {
		return append(r, err.Error())
	}
	var gap *pb.StorageGap
	for _, g := range freeGaps(doc, sector, p.DiskSizeBytes/sector) {
		if g.StartBytes == req.GetGapStartBytes() {
			gap = g
		}
	}
	if gap == nil {
		return append(r, "there is no free space starting there any more; read the layout again")
	}
	start := (gap.StartBytes + partMiB - 1) / partMiB * partMiB
	end := (gap.StartBytes + gap.SizeBytes) / partMiB * partMiB
	if req.GetSizeBytes() < 0 {
		return append(r, "the size cannot be negative")
	}
	size := end - start
	if req.GetSizeBytes() > 0 {
		size = req.GetSizeBytes()
	}
	if size < partMiB || size%partMiB != 0 && req.GetSizeBytes() > 0 {
		return append(r, "a partition is a whole number of MiB, at least 1 MiB")
	}
	if start+size > end {
		return append(r, fmt.Sprintf("%s does not fit in the free space (%s is free there)", fmtSize(size), fmtSize(end-start)))
	}
	p.StartBytes, p.SizeBytes = start, size
	p.Summary = fmt.Sprintf("Add a %s partition on %s", fmtSize(size), p.Disk)
	p.Before = fmt.Sprintf("%d partitions; %s is free at %s", len(doc.Table.Partitions), fmtSize(end-start), fmtSize(start))
	p.After = fmt.Sprintf("%d partitions; a new %s partition at %s, with no filesystem", len(doc.Table.Partitions)+1, fmtSize(size), fmtSize(start))
	p.Steps = []string{
		"save the partition table",
		fmt.Sprintf("sfdisk --no-reread --append %s: start=%d, size=%d, type=%s%s", p.Disk, start/sector, size/sector, typeID, nameClause(req.GetLabel())),
		"read the table back and check the new partition",
	}
	return r
}

func nameClause(l string) string {
	if l == "" {
		return ""
	}
	return fmt.Sprintf(", name=%q", l)
}

func orDefault(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// partitionUse says what a partition is doing now (mounted, swap, a member of RAID, LVM or encryption, or holding
// another device), or "". The lsblk tree of the disk is what the storage view reads too.
func partitionUse(d *fmtNode, node string) string {
	use := ""
	walkFmt(d, func(n *fmtNode) {
		if n.Path != node && "/dev/"+n.Name != node || use != "" {
			return
		}
		switch {
		case n.Mountpoint == "[SWAP]" || n.Fstype == "swap":
			use = "it is used as swap"
		case n.Mountpoint != "":
			use = "it is mounted at " + n.Mountpoint
		case n.Fstype == "linux_raid_member":
			use = "it is a member of a RAID array"
		case n.Fstype == "LVM2_member":
			use = "it is a physical volume of LVM"
		case n.Fstype == "crypto_LUKS":
			use = "it is encrypted (LUKS)"
		case len(n.Children) > 0:
			use = "another device (" + n.Children[0].Name + ") is built on it"
		}
	})
	return use
}

func planLabel(p *pb.PartitionPlan, req *pb.PartitionRequest, doc sfdiskDoc, sector int64, d *fmtNode) []string {
	if doc.Table.Label != "gpt" {
		return []string{"only a GPT disk has partition names"}
	}
	if !rePartLabel.MatchString(req.GetLabel()) {
		return []string{"a name is up to 36 letters, digits, spaces, dots, dashes and underscores"}
	}
	part := doc.find(p.Disk, req.GetNumber())
	if part == nil {
		return []string{fmt.Sprintf("the disk has no partition %d", req.GetNumber())}
	}
	p.StartBytes, p.SizeBytes = part.Start*sector, part.Size*sector
	p.Summary = fmt.Sprintf("Rename %s", part.Node)
	p.Before = fmt.Sprintf("named %q", part.Name)
	p.After = fmt.Sprintf("named %q", req.GetLabel())
	p.Warnings = append(p.Warnings, "an /etc/fstab line that finds this partition by its name (PARTLABEL=) stops matching after the rename")
	if use := partitionUse(d, part.Node); use != "" {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s is in use (%s); only its name in the table changes, and the kernel is told afterwards", part.Node, use))
	}
	p.Steps = []string{"save the partition table", fmt.Sprintf("sfdisk --no-reread --part-label %s %d %q", p.Disk, req.GetNumber(), req.GetLabel()), "read the table back and check the name"}
	return nil
}

func planType(p *pb.PartitionPlan, req *pb.PartitionRequest, doc sfdiskDoc, sector int64, d *fmtNode) []string {
	part := doc.find(p.Disk, req.GetNumber())
	if part == nil {
		return []string{fmt.Sprintf("the disk has no partition %d", req.GetNumber())}
	}
	typeID, err := partTypeID(doc.Table.Label, req.GetTypeId())
	if err != nil {
		return []string{err.Error()}
	}
	if systemPartTypes[strings.ToLower(typeID)] != "" || systemPartTypes[strings.ToLower(part.Type)] != "" {
		return []string{"a boot or system partition type is not set or removed from here"}
	}
	if doc.Table.Label == "dos" && (extendedDos(typeID) || extendedDos(part.Type)) {
		return []string{"an extended partition type is not set or removed from here"}
	}
	if use := partitionUse(d, part.Node); use != "" {
		return []string{fmt.Sprintf("the type of %s is not changed while %s; stop using it or remove it from that first", part.Node, use)}
	}
	p.StartBytes, p.SizeBytes = part.Start*sector, part.Size*sector
	p.Summary = fmt.Sprintf("Set the type of %s", part.Node)
	p.Before = "type " + part.Type
	p.After = "type " + typeID
	p.Warnings = append(p.Warnings, "the type is only a mark in the table; the data on the partition is not changed, but tools and the boot process may treat the partition differently")
	p.Steps = []string{"save the partition table", fmt.Sprintf("sfdisk --no-reread --part-type %s %d %s", p.Disk, req.GetNumber(), typeID), "read the table back and check the type"}
	return nil
}

// saveTable writes sfdisk's dump of the table to a file only root can read, and returns its path.
func saveTable(ctx context.Context, e sysEnv, disk string) (string, error) {
	out, err := e.run(ctx, "sfdisk", "--dump", disk)
	if err != nil || len(out) == 0 {
		return "", fmt.Errorf("the partition table could not be saved first (%v), so nothing was written", err)
	}
	dir := e.fs.path(partitionTableDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("the partition table could not be saved first (%v), so nothing was written", err)
	}
	// A saved table is never overwritten: two changes in the same second must each keep their own.
	for i := 0; i < 100; i++ {
		file := filepath.Join(dir, fmt.Sprintf("%s-%d-%d.sfdisk", path.Base(disk), time.Now().UnixNano(), i))
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("the partition table could not be saved first (%v), so nothing was written", err)
		}
		_, werr := f.Write(out)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return "", fmt.Errorf("the partition table could not be saved first (%v), so nothing was written", werr)
		}
		return file, nil
	}
	return "", fmt.Errorf("the partition table could not be saved first (no free file name), so nothing was written")
}

// restoreTable puts a saved table back with sfdisk.
func restoreTable(ctx context.Context, e sysEnv, disk, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if e.runIn == nil {
		return fmt.Errorf("no way to give sfdisk the saved table")
	}
	_, err = e.runIn(ctx, string(b), "sfdisk", "--no-reread", disk)
	return err
}

// restoreRefusal reads the table again before the saved one is put back, so that a restore never overwrites a newer
// table. It answers "" when the table on the disk is still the one that was saved or one this change made from it
// (same table kind and the same table id), and says why not otherwise: a disk that was formatted or partitioned
// in between has a new id.
func restoreRefusal(ctx context.Context, e sysEnv, disk string, before sfdiskDoc) string {
	now, err := readSfdisk(ctx, e, disk)
	if err != nil {
		return "the table on the disk could not be read again, so it is not known whether it is still the one that was changed"
	}
	if now.Table.Label != before.Table.Label || now.Table.ID != before.Table.ID {
		return "the table on the disk is no longer the one that was changed (it has another kind or id), so something else changed the disk in between"
	}
	return ""
}

// keepNewestTables removes the oldest saved tables of a disk and keeps the newest keepSavedTables.
func keepNewestTables(e sysEnv, disk string) {
	dir := e.fs.path(partitionTableDir)
	names, err := filepath.Glob(filepath.Join(dir, path.Base(disk)+"-*.sfdisk"))
	if err != nil || len(names) <= keepSavedTables {
		return
	}
	sort.Strings(names)
	for _, n := range names[:len(names)-keepSavedTables] {
		_ = os.Remove(n)
	}
}

// verifyPartition checks that the table now says what the plan said it would.
func verifyPartition(doc sfdiskDoc, p *pb.PartitionPlan, req *pb.PartitionRequest, before sfdiskDoc, sector int64) error {
	switch p.Action {
	case "add":
		if len(doc.Table.Partitions) != len(before.Table.Partitions)+1 {
			return fmt.Errorf("the table has %d partitions, expected %d", len(doc.Table.Partitions), len(before.Table.Partitions)+1)
		}
		for _, q := range doc.Table.Partitions {
			if q.Start == p.StartBytes/sector && q.Size == p.SizeBytes/sector {
				return nil
			}
		}
		return fmt.Errorf("the new partition is not where it was planned")
	case "label":
		if q := doc.find(p.Disk, req.GetNumber()); q == nil || q.Name != req.GetLabel() {
			return fmt.Errorf("the partition's name is not the new one")
		}
	case "delete":
		return verifyDelete(doc, before, p, req)
	case "movebackup":
		return verifyMoveBackup(doc, before, p, sector)
	case "grow":
		q := doc.find(p.Disk, req.GetNumber())
		old := before.find(p.Disk, req.GetNumber())
		if q == nil || old == nil || q.Start != old.Start || q.Size*sector != p.SizeBytes || len(doc.Table.Partitions) != len(before.Table.Partitions) {
			return fmt.Errorf("the partition is not the size that was planned")
		}
	case "type":
		want, _ := partTypeID(doc.Table.Label, req.GetTypeId())
		if q := doc.find(p.Disk, req.GetNumber()); q == nil || !strings.EqualFold(q.Type, want) {
			return fmt.Errorf("the partition's type is not the new one")
		}
	}
	return nil
}

func applyPartition(ctx context.Context, e sysEnv, req *pb.PartitionRequest) (*pb.PartitionResult, error) {
	p, err := planPartition(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if len(p.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "this disk is not changed: "+strings.Join(p.Refusals, "; "))
	}
	if !req.GetAck() {
		return nil, status.Error(codes.InvalidArgument, "confirm the plan for this disk first")
	}
	if req.GetSerial() != p.Serial || req.GetWwn() != p.Wwn {
		return nil, status.Error(codes.FailedPrecondition, "the disk's serial number or world-wide name is not the one you were shown, so it may be a different disk; read the plan again")
	}
	if req.GetPlanDigest() != p.Digest {
		return nil, status.Error(codes.FailedPrecondition, "the disk or the node changed since you looked, read the plan again")
	}
	if e.runIn == nil && (p.Action == "add" || p.Action == "grow") {
		return nil, status.Error(codes.FailedPrecondition, "this agent cannot give sfdisk a script")
	}
	// The same lock as a format and a settings change: while this holds it, neither starts, and a change that
	// was already running has recorded itself, which the plan below sees.
	releaseDisk, busyDisk := diskWorkStart("a partition change on " + p.Disk)
	if busyDisk != "" {
		return nil, status.Error(codes.FailedPrecondition, busyDisk+" is running right now; wait for it to finish")
	}
	defer releaseDisk()

	// Right before the write: the same disk, the same table, and still nothing that refuses it.
	again, err := planPartition(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if again.Digest != p.Digest || len(again.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "the disk changed just before it would have been written, so nothing was written; read the plan again")
	}
	before, err := readSfdisk(ctx, e, p.Disk)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	sector := before.Table.SectorSize
	if sector <= 0 {
		sector = 512
	}
	res := &pb.PartitionResult{Disk: p.Disk, Action: p.Action, Summary: p.Summary}
	saved, err := saveTable(ctx, e, p.Disk)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	res.SavedTable = strings.TrimPrefix(saved, strings.TrimSuffix(e.fs.root, "/"))
	res.Steps = append(res.Steps, "saved the partition table to "+res.SavedTable)
	keepNewestTables(e, p.Disk)
	res.Steps = append(res.Steps, fmt.Sprintf("the newest %d saved tables of this disk are kept in %s", keepSavedTables, partitionTableDir))

	wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	werr := writePartition(wctx, e, p, req, sector, res)
	var after sfdiskDoc
	if werr == nil {
		if after, werr = readSfdisk(wctx, e, p.Disk); werr == nil {
			werr = verifyPartition(after, p, req, before, sector)
		}
	}
	fsNote := ""
	if werr == nil && p.Action == "grow" {
		// The file system can take long, so it has its own time. Until the kernel has the new size nothing else has
		// changed, so a failure up to there puts the saved table back like any other.
		gctx, gcancel := context.WithTimeout(ctx, growWait+time.Minute)
		werr, fsNote = growAfterTable(gctx, e, p, req, sector, res)
		gcancel()
	}
	if werr != nil {
		res.Steps = append(res.Steps, "the change failed: "+werr.Error())
		// Putting the table back has its own time: the change may have failed because its time ran out.
		wctx, rcancel := cleanUpContext(ctx, 2*time.Minute)
		defer rcancel()
		if why := restoreRefusal(wctx, e, p.Disk, before); why != "" {
			res.Steps = append(res.Steps, "the saved table was not put back: "+why)
			return res, status.Errorf(codes.Internal, "the change failed (%v); the saved table was not put back because %s. It is in %s", werr, why, res.SavedTable)
		}
		if rerr := restoreTable(wctx, e, p.Disk, saved); rerr != nil {
			return res, status.Errorf(codes.Internal, "the change failed (%v) and the saved table could not be put back (%v); it is in %s: put it back with sfdisk --no-reread %s < that file, then make the kernel match with partx --update (or restart the node)", werr, rerr, res.SavedTable, p.Disk)
		}
		res.Restored = true
		res.Steps = append(res.Steps, "put the saved partition table back")
		if p.Action == "grow" {
			// The kernel may already have taken the larger size: put it back on the old one, or say that it could not be.
			n := fmt.Sprint(req.GetNumber())
			if out, kerr := e.run(wctx, "partx", "--update", "--nr", n, p.Disk); kerr != nil {
				why := fmt.Sprintf("the kernel could not be put back on the old size (%v: %s); it may still list the larger partition: run partx --update --nr %s %s or restart the node", kerr, strings.TrimSpace(firstLine(string(out), nil)), n, p.Disk)
				res.Steps = append(res.Steps, why)
				return res, status.Errorf(codes.Internal, "the change did not work (%v); the saved partition table was put back, but %s", werr, why)
			}
			res.Steps = append(res.Steps, "told the kernel the old size again")
		}
		return res, status.Errorf(codes.Internal, "the change did not work (%v); the saved partition table was put back", werr)
	}
	if fsNote != "" {
		res.Steps = append(res.Steps, fsNote)
		return res, status.Errorf(codes.Internal, "the partition was made larger, but %s. The table as it was is saved in %s", fsNote, res.SavedTable)
	}
	if p.Action != "grow" && p.Action != "movebackup" { // a grow already told the kernel; a moved backup table is not in the kernel
		tellKernel(wctx, e, p, req.GetNumber(), after, sector)
	}
	if e.has("udevadm") {
		_, _ = e.run(wctx, "udevadm", "settle", "--timeout=20")
	}
	res.Steps = append(res.Steps, "read the table back: it is as planned")
	if p.Action == "add" {
		res.Steps = append(res.Steps, kernelSeesNewPartition(e, p, after, sector))
	} else if p.Action == "delete" {
		res.Steps = append(res.Steps, kernelListsRemoved(e, p, req.GetNumber()))
	} else if (p.Action == "label" || p.Action == "type") && diskPartitionInUse(wctx, e, p.Disk) {
		res.Steps = append(res.Steps, "the kernel still has the old table for this disk because a partition of it is in use: the new "+map[string]string{"label": "name", "type": "type"}[p.Action]+" shows in /dev/disk/by-partlabel and in udev after a restart of the node or once the disk is no longer in use")
	}
	return res, nil
}

// diskPartitionInUse says whether any partition of the disk is mounted or used as swap, which is what keeps the
// kernel from reading a changed table.
func diskPartitionInUse(ctx context.Context, e sysEnv, disk string) bool {
	d, err := readFormatDisk(ctx, e, disk)
	if err != nil {
		return false
	}
	used := false
	walkFmt(d, func(n *fmtNode) {
		if n.Type == "part" && n.Mountpoint != "" {
			used = true
		}
	})
	return used
}

// newPartitionNode is the device node of the partition an add just made, found in the table by where it starts.
func newPartitionNode(p *pb.PartitionPlan, after sfdiskDoc, sector int64) string {
	for _, q := range after.Table.Partitions {
		if q.Start == p.StartBytes/sector && q.Size == p.SizeBytes/sector {
			return path.Base(q.Node)
		}
	}
	return ""
}

// tellKernel makes the kernel know about the change after it was written without a re-read. A new partition is
// added with partx, which only adds that one partition and so works while another partition of the disk is mounted
// (a real run showed partprobe does not add it then); partprobe is the fallback where partx is missing.
func tellKernel(ctx context.Context, e sysEnv, p *pb.PartitionPlan, number int32, after sfdiskDoc, sector int64) {
	if p.Action == "add" && e.has("partx") {
		if m := trailingNumber.FindString(newPartitionNode(p, after, sector)); m != "" {
			_, _ = e.run(ctx, "partx", "--add", "--nr", m, p.Disk)
			return
		}
	}
	if p.Action == "delete" && e.has("partx") {
		// The partition is not in use (refused otherwise), so the kernel can drop just that one.
		if _, err := e.run(ctx, "partx", "--delete", "--nr", fmt.Sprint(number), p.Disk); err == nil {
			return
		}
	}
	if e.has("partprobe") {
		_, _ = e.run(ctx, "partprobe", p.Disk)
	}
}

// kernelSeesNewPartition says whether the kernel lists the partition that was just added, from /sys/block. A disk
// with a partition in use is written without the kernel re-reading it, so the kernel may not have it yet; the
// answer is part of the result so the person is told, not left to find out.
func kernelSeesNewPartition(e sysEnv, p *pb.PartitionPlan, after sfdiskDoc, sector int64) string {
	node := newPartitionNode(p, after, sector)
	if node == "" {
		return "could not tell whether the kernel lists the new partition"
	}
	dir := filepath.Join(sysBlockDir, path.Base(p.Disk), node)
	start, size := sysfsString(e, dir, "start"), sysfsString(e, dir, "size")
	wantStart, wantSize := fmt.Sprint(p.StartBytes/sector), fmt.Sprint(p.SizeBytes/sector)
	switch {
	case start == wantStart && size == wantSize:
		return "the kernel lists the new partition (" + node + ")"
	case start != "" || size != "":
		// Something else holds this number in the kernel, for example a partition an earlier change added and a later
		// restore of the table removed from the disk; partx --add cannot replace it.
		return fmt.Sprintf("the kernel has a different partition with this number (%s: start %s, size %s sectors): it is not in sync with the disk's table; restart the node, or remove it with partx --delete once it is not in use", node, start, size)
	}
	return "the kernel does not list the new partition (" + node + ") yet: it is in the table, but it can only be used after a restart of the node or once partx --add succeeds"
}

// writePartition runs the one sfdisk command that changes the table.
func writePartition(ctx context.Context, e sysEnv, p *pb.PartitionPlan, req *pb.PartitionRequest, sector int64, res *pb.PartitionResult) error {
	switch p.Action {
	case "add":
		typeID, err := partTypeID(p.Table, orDefault(req.GetTypeId(), "linux"))
		if err != nil {
			return err
		}
		script := fmt.Sprintf("start=%d, size=%d, type=%s%s\n", p.StartBytes/sector, p.SizeBytes/sector, typeID, nameClause(req.GetLabel()))
		res.Steps = append(res.Steps, "sfdisk --no-reread --append "+p.Disk)
		if out, err := e.runIn(ctx, script, "sfdisk", "--no-reread", "--append", p.Disk); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	case "delete":
		res.Steps = append(res.Steps, fmt.Sprintf("sfdisk --no-reread --delete %s %d", p.Disk, req.GetNumber()))
		if out, err := e.run(ctx, "sfdisk", "--no-reread", "--delete", p.Disk, fmt.Sprint(req.GetNumber())); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	case "movebackup":
		res.Steps = append(res.Steps, "sfdisk --no-reread --relocate gpt-bak-std "+p.Disk)
		if out, err := e.run(ctx, "sfdisk", "--no-reread", "--relocate", "gpt-bak-std", p.Disk); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	case "grow":
		res.Steps = append(res.Steps, fmt.Sprintf("sfdisk --no-reread -N %d %s", req.GetNumber(), p.Disk))
		if out, err := e.runIn(ctx, fmt.Sprintf("size=%d\n", p.SizeBytes/sector), "sfdisk", "--no-reread", "-N", fmt.Sprint(req.GetNumber()), p.Disk); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	case "label":
		res.Steps = append(res.Steps, "sfdisk --no-reread --part-label")
		if out, err := e.run(ctx, "sfdisk", "--no-reread", "--part-label", p.Disk, fmt.Sprint(req.GetNumber()), req.GetLabel()); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	case "type":
		typeID, err := partTypeID(p.Table, req.GetTypeId())
		if err != nil {
			return err
		}
		res.Steps = append(res.Steps, "sfdisk --no-reread --part-type")
		if out, err := e.run(ctx, "sfdisk", "--no-reread", "--part-type", p.Disk, fmt.Sprint(req.GetNumber()), typeID); err != nil {
			return fmt.Errorf("sfdisk failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
		}
	}
	return nil
}

// PlanPartition says what a partition change would do and whether it is allowed. Nothing is written.
func (s *AgentService) PlanPartition(ctx context.Context, req *pb.PartitionRequest) (*pb.PartitionPlan, error) {
	return planPartition(ctx, realSysEnv(), req)
}

// ApplyPartition makes one partition change, with the table saved first.
func (s *AgentService) ApplyPartition(ctx context.Context, req *pb.PartitionRequest) (*pb.PartitionResult, error) {
	return applyPartition(ctx, realSysEnv(), req)
}
