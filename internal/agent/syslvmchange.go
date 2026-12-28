package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// LVM changes: a volume group on unused partitions, a logical volume in it, and a larger logical volume.
//
// What is never done from here: touching the volume group that holds the root file system, making anything
// smaller, removing anything, moving data (pvmove) or converting a volume (lvconvert). A group or a volume that was
// made here and then fails to verify is taken away again; a volume that was made larger stays larger, because
// reducing one can lose data, and the error says so.

var reLvmName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+_.-]{0,62}$`)

const maxLvmDevices = 8

// lvmWait bounds one LVM command and the file system work after it; a variable for tests.
var lvmWait = 5 * time.Minute

// lvmGroup is what vgs says about one volume group.
type lvmGroup struct {
	name   string
	size   int64
	free   int64
	extent int64
	attr   string
}

// lvmVolume is what lvs says about one logical volume.
type lvmVolume struct {
	name, vg, attr, segtype string
	size                    int64
}

func lvmGroups(ctx context.Context, e sysEnv) ([]lvmGroup, error) {
	rows, ok := lvmRows(ctx, e, "vgs", "vg_name,vg_size,vg_free,vg_extent_size,vg_attr", func(x lvmReport) []map[string]string { return x.Report[0].VG })
	if !ok {
		return nil, fmt.Errorf("the LVM tools did not answer (they need root), so the volume groups could not be read")
	}
	var out []lvmGroup
	for _, r := range rows {
		out = append(out, lvmGroup{name: r["vg_name"], size: lvmBytes(r["vg_size"]), free: lvmBytes(r["vg_free"]), extent: lvmBytes(r["vg_extent_size"]), attr: r["vg_attr"]})
	}
	return out, nil
}

func lvmVolumes(ctx context.Context, e sysEnv) ([]lvmVolume, error) {
	rows, ok := lvmRows(ctx, e, "lvs", "lv_name,vg_name,lv_size,lv_attr,segtype", func(x lvmReport) []map[string]string { return x.Report[0].LV })
	if !ok {
		return nil, fmt.Errorf("the LVM tools did not answer (they need root), so the logical volumes could not be read")
	}
	var out []lvmVolume
	for _, r := range rows {
		out = append(out, lvmVolume{name: r["lv_name"], vg: r["vg_name"], size: lvmBytes(r["lv_size"]), attr: r["lv_attr"], segtype: r["segtype"]})
	}
	return out, nil
}

// lvmRoundUp is a size made a whole number of extents, which is what LVM does with it.
func lvmRoundUp(n, extent int64) int64 {
	if extent <= 0 {
		return n
	}
	return (n + extent - 1) / extent * extent
}

// lvmDigest is a fingerprint of the plan as it was read, so that a confirmation covers exactly that plan. It is
// SHA-256 because it covers names read from disks, and it is not a secret. The refusals are not part of it.
func lvmDigest(p *pb.LvmPlan) string {
	return planFingerprint([]string{p.Action, p.Vg, p.Lv, fmt.Sprint(p.SizeBytes), p.Summary, p.Before, p.After}, p.Ids, p.Steps)
}

// planFingerprint is the SHA-256 of a plan's fields, ids and steps, each one length-prefixed so that a boundary
// cannot move.
func planFingerprint(fields, ids, steps []string) string {
	h := sha256.New()
	field := func(s string) { fmt.Fprintf(h, "%d:%s\n", len(s), s) }
	for _, s := range fields {
		field(s)
	}
	for _, s := range ids {
		field("i:" + s)
	}
	for _, s := range steps {
		field("s:" + s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// lvmGroupHoldsRoot says whether the root file system rests on one of the group's volumes.
func lvmGroupHoldsRoot(e sysEnv, vg string, lvs []lvmVolume) bool {
	sc := newStorageContext(e)
	for _, l := range lvs {
		if l.vg == vg && sc.root[resolveDev(e, mapperName(l.vg, l.name))] {
			return true
		}
	}
	return false
}

func planLvm(ctx context.Context, e sysEnv, req *pb.LvmRequest) (*pb.LvmPlan, error) {
	action := req.GetAction()
	need := map[string][]string{"createvg": {"pvcreate", "vgcreate", "vgremove", "pvremove", "vgs", "lsblk", "blkid"}, "createlv": {"lvcreate", "lvremove", "lvs", "vgs"}, "extendlv": {"lvextend", "lvs", "vgs"}}
	tools, ok := need[action]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "the action must be createvg, createlv or extendlv")
	}
	for _, b := range tools {
		if !e.has(b) {
			return nil, status.Error(codes.FailedPrecondition, b+" is not installed, so LVM cannot be changed (the lvm2 package)")
		}
	}
	if !reLvmName.MatchString(req.GetVg()) {
		return nil, status.Error(codes.InvalidArgument, "the volume group's name must start with a letter or digit and use only letters, digits and + _ . -")
	}
	if action != "createvg" && !reLvmName.MatchString(req.GetLv()) {
		return nil, status.Error(codes.InvalidArgument, "the logical volume's name must start with a letter or digit and use only letters, digits and + _ . -")
	}
	p := &pb.LvmPlan{Action: action, Vg: req.GetVg(), Lv: req.GetLv()}
	var refusals []string
	if msg := lvmCommonRefusals(e); len(msg) > 0 {
		refusals = append(refusals, msg...)
	}
	vgs, err := lvmGroups(ctx, e)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	lvs, err := lvmVolumes(ctx, e)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	switch action {
	case "createvg":
		refusals = append(refusals, planCreateVg(ctx, e, p, req, vgs)...)
	case "createlv":
		refusals = append(refusals, planCreateLv(ctx, e, p, req, vgs, lvs)...)
	case "extendlv":
		refusals = append(refusals, planExtendLv(ctx, e, p, req, vgs, lvs)...)
	}
	p.Digest = lvmDigest(p)
	sort.Strings(refusals)
	p.Refusals = dedupe(refusals)
	return p, nil
}

// lvmCommonRefusals are the reasons that hold for every LVM change: work already going on that must not overlap.
func lvmCommonRefusals(e sysEnv) []string {
	var r []string
	if busy := formattingNow(); busy != "" {
		r = append(r, "a disk is being formatted right now ("+busy+")")
	}
	if pending := restartPending(); pending != "" {
		r = append(r, "a "+pending+" of this node is about to start")
	}
	if msg := settingsChangeBusy(); msg != "" {
		r = append(r, msg)
	}
	return r
}

func findGroup(vgs []lvmGroup, name string) *lvmGroup {
	for i := range vgs {
		if vgs[i].name == name {
			return &vgs[i]
		}
	}
	return nil
}

func findVolume(lvs []lvmVolume, vg, name string) *lvmVolume {
	for i := range lvs {
		if lvs[i].vg == vg && lvs[i].name == name {
			return &lvs[i]
		}
	}
	return nil
}

// lvmGroupUsable refuses a group that is partly missing, exported, read-only or the one that holds the root file system.
func lvmGroupUsable(e sysEnv, g *lvmGroup, lvs []lvmVolume) string {
	a := g.attr
	switch {
	case len(a) < 4:
		return "the group's state could not be read"
	case a[0] != 'w':
		return fmt.Sprintf("the group %s is read-only", g.name)
	case a[2] == 'x':
		return fmt.Sprintf("the group %s is exported", g.name)
	case a[3] == 'p':
		return fmt.Sprintf("the group %s is missing a physical volume, so it is not changed", g.name)
	}
	if lvmGroupHoldsRoot(e, g.name, lvs) {
		return fmt.Sprintf("the group %s holds the root file system, so it is not changed from here", g.name)
	}
	return ""
}

// planCreateVg checks each partition and says what would be written to it.
func planCreateVg(ctx context.Context, e sysEnv, p *pb.LvmPlan, req *pb.LvmRequest, vgs []lvmGroup) []string {
	var r []string
	devs := req.GetDevices()
	if len(devs) == 0 || len(devs) > maxLvmDevices {
		return []string{fmt.Sprintf("choose between 1 and %d partitions", maxLvmDevices)}
	}
	if findGroup(vgs, req.GetVg()) != nil {
		r = append(r, fmt.Sprintf("a volume group named %s exists already", req.GetVg()))
	}
	seen := map[string]bool{}
	var total int64
	var names []string
	for _, dev := range devs {
		if !reFormatDevice.MatchString(dev) || strings.Contains(dev, "..") {
			r = append(r, fmt.Sprintf("%q is not a device name such as /dev/sdb1", dev))
			continue
		}
		if seen[dev] {
			r = append(r, dev+" is listed twice")
			continue
		}
		seen[dev] = true
		size, why := lvmDeviceUnused(ctx, e, &p.Ids, dev)
		r = append(r, why...)
		total += size
		names = append(names, dev)
	}
	sort.Strings(names)
	p.SizeBytes = total
	p.Summary = fmt.Sprintf("Make volume group %s from %s", req.GetVg(), strings.Join(names, ", "))
	p.Before = fmt.Sprintf("%s: not used by LVM", strings.Join(names, ", "))
	p.After = fmt.Sprintf("volume group %s of about %s, with no logical volumes yet", req.GetVg(), fmtSize(total))
	p.Warnings = append(p.Warnings,
		"An LVM label is written to the start of each partition. The partitions show no file system, but they may still hold data from before: anything there that is not a recognised file system is overwritten by the label and lost. Compare the ids below with the disk you mean.")
	for _, d := range names {
		p.Steps = append(p.Steps, "pvcreate "+d)
	}
	p.Steps = append(p.Steps, "vgcreate "+req.GetVg()+" "+strings.Join(names, " "), "read the group back and check it has these physical volumes and nothing else")
	p.Warnings = append(p.Warnings, "If a step fails, the group and the physical volumes made here are taken away again.")
	p.NeedsAck = true
	return r
}

// lvmDeviceUnused says why one partition may not become a physical volume, and adds its ids to the plan.
func lvmDeviceUnused(ctx context.Context, e sysEnv, ids *[]string, dev string) (int64, []string) {
	var r []string
	d, err := readFormatDisk(ctx, e, dev)
	if err != nil {
		return 0, []string{err.Error()}
	}
	switch {
	case d.Type == "loop" && formatAllowLoop:
	case d.Type != "part":
		r = append(r, fmt.Sprintf("%s is a %s; a partition is used here", dev, d.Type))
	}
	if d.Size <= 0 {
		r = append(r, dev+" reports no size")
	}
	// Boot and system partitions carry no signature, so they would pass every other check.
	pt := strings.ToLower(d.PartType)
	switch {
	case d.Type == "loop" && formatAllowLoop:
	case pt == "":
		r = append(r, dev+": its partition type could not be read, so it is not known not to be a boot or system partition")
	case systemPartTypes[pt] != "":
		r = append(r, fmt.Sprintf("%s is %s; it is not used here", dev, systemPartTypes[pt]))
	case pt == "0xef" || pt == "ef":
		r = append(r, dev+" is an EFI system partition; it is not used here")
	}
	if d.RO {
		r = append(r, dev+" is read-only")
	}
	if k := sharedKind(e, dev); k != "" {
		r = append(r, fmt.Sprintf("%s is on a %s, reached over the network and possibly used by other machines; it is never changed from here", dev, k))
	}
	if d.ProbeErr != "" {
		r = append(r, d.ProbeErr+", so what is on it was not checked")
	}
	if d.Fstype != "" {
		r = append(r, fmt.Sprintf("%s holds a %s signature; erase it by formatting the disk first if it is not wanted", dev, d.Fstype))
	}
	if why := partitionUse(d, dev); why != "" {
		r = append(r, fmt.Sprintf("%s is in use: %s", dev, why))
	}
	if m := newStorageContext(e).mounts[dev]; len(m) > 0 {
		r = append(r, fmt.Sprintf("%s is in use: it is mounted at %s", dev, strings.Join(m, ", ")))
	}
	if len(d.Children) > 0 {
		r = append(r, dev+" has another device built on it")
	}
	if holders, herr := holdersChecked(e, dev); herr != nil {
		r = append(r, fmt.Sprintf("could not tell whether something is built on %s (%v)", dev, herr))
	} else if holders != "" {
		r = append(r, fmt.Sprintf("%s is held by %s", dev, holders))
	}
	if why := partitionFstabRefusal(e, d, dev); why != "" {
		r = append(r, why)
	}
	if procs, unchecked := openOnDevice(ctx, e, dev); len(procs) > 0 {
		r = append(r, fmt.Sprintf("%s is open by %s", dev, strings.Join(procs, ", ")))
	} else if unchecked != "" {
		r = append(r, unchecked)
	}
	r = append(r, lvmParentRefusals(ctx, e, ids, dev, d)...)
	*ids = append(*ids, fmt.Sprintf("%s: %s, partition id %s, partition name %q", dev, fmtSize(int64(d.Size)), d.PartUUID, d.PartLabel))
	return int64(d.Size), r
}

// lvmParentRefusals holds the disk a partition is on to the same rule as every other disk change, and adds the
// disk's serial number to the plan.
func lvmParentRefusals(ctx context.Context, e sysEnv, ids *[]string, dev string, d *fmtNode) []string {
	if d.Type == "loop" {
		return nil
	}
	parent := wholeDisk(dev)
	if parent == dev {
		return []string{dev + " is not a partition of a disk"}
	}
	pd, err := readFormatDisk(ctx, e, parent)
	if err != nil {
		return []string{err.Error()}
	}
	*ids = append(*ids, fmt.Sprintf("the disk of %s is %s, model %q, serial %q, world-wide name %q, table id %s", dev, parent, pd.Model, pd.Serial, pd.Wwn, pd.PtUUID))
	var r []string
	for _, why := range partitionRefusals(ctx, e, pd, "") {
		r = append(r, fmt.Sprintf("%s: %s", parent, why))
	}
	return r
}

// lvmSize works out how much a request asks for: all the free space, or a size made whole extents.
func lvmSize(req *pb.LvmRequest, g *lvmGroup) (int64, string) {
	if req.GetUseAllFree() {
		if g.free <= 0 {
			return 0, fmt.Sprintf("the group %s has no free space", g.name)
		}
		return g.free, ""
	}
	if req.GetSizeBytes() <= 0 {
		return 0, "give a size, or choose all the free space"
	}
	n := lvmRoundUp(req.GetSizeBytes(), g.extent)
	if n > g.free {
		return 0, fmt.Sprintf("%s was asked for, but the group %s has only %s free", fmtSize(n), g.name, fmtSize(g.free))
	}
	return n, ""
}

func planCreateLv(ctx context.Context, e sysEnv, p *pb.LvmPlan, req *pb.LvmRequest, vgs []lvmGroup, lvs []lvmVolume) []string {
	g := findGroup(vgs, req.GetVg())
	if g == nil {
		return []string{fmt.Sprintf("there is no volume group %s", req.GetVg())}
	}
	var r []string
	if why := lvmGroupUsable(e, g, lvs); why != "" {
		r = append(r, why)
	}
	if findVolume(lvs, g.name, req.GetLv()) != nil {
		r = append(r, fmt.Sprintf("%s already has a logical volume named %s", g.name, req.GetLv()))
	}
	fs := req.GetFstype()
	switch fs {
	case "":
	case "ext4", "xfs":
		if !e.has("mkfs." + fs) {
			r = append(r, "mkfs."+fs+" is not installed, so the file system cannot be made")
		}
	default:
		r = append(r, "the file system must be ext4 or xfs, or none")
	}
	size, why := lvmSize(req, g)
	if why != "" {
		r = append(r, why)
	}
	p.SizeBytes = size
	dev := mapperName(g.name, req.GetLv())
	p.Summary = fmt.Sprintf("Make logical volume %s/%s of %s", g.name, req.GetLv(), fmtSize(size))
	p.Before = fmt.Sprintf("group %s: %s free of %s", g.name, fmtSize(g.free), fmtSize(g.size))
	p.After = fmt.Sprintf("group %s: %s free; %s is a new volume", g.name, fmtSize(g.free-size), dev)
	p.Ids = append(p.Ids, fmt.Sprintf("group %s: %s, %s free, extent size %s", g.name, fmtSize(g.size), fmtSize(g.free), fmtSize(g.extent)))
	p.Steps = []string{fmt.Sprintf("lvcreate --yes -n %s -L %db %s", req.GetLv(), size, g.name)}
	if fs != "" {
		p.Steps = append(p.Steps, fmt.Sprintf("mkfs.%s on %s (nothing is mounted)", fs, dev))
	}
	p.Steps = append(p.Steps, "read the volume back and check its size")
	p.Warnings = append(p.Warnings, "The new volume is not mounted and is not added to /etc/fstab. Space the group had free may hold old data; LVM clears the start of the volume. If a step fails, the volume made here is removed again.")
	return r
}

func planExtendLv(ctx context.Context, e sysEnv, p *pb.LvmPlan, req *pb.LvmRequest, vgs []lvmGroup, lvs []lvmVolume) []string {
	g := findGroup(vgs, req.GetVg())
	if g == nil {
		return []string{fmt.Sprintf("there is no volume group %s", req.GetVg())}
	}
	var r []string
	if why := lvmGroupUsable(e, g, lvs); why != "" {
		r = append(r, why)
	}
	lv := findVolume(lvs, g.name, req.GetLv())
	if lv == nil {
		return append(r, fmt.Sprintf("%s has no logical volume named %s", g.name, req.GetLv()))
	}
	if lv.segtype != "linear" || len(lv.attr) == 0 || lv.attr[0] != '-' {
		r = append(r, fmt.Sprintf("%s/%s is not a plain linear volume (%s); only those are made larger from here", g.name, lv.name, lvmKind(lv.segtype, lv.attr)))
	}
	size, why := lvmSize(req, g)
	if why != "" {
		r = append(r, why)
	}
	p.SizeBytes = size
	dev := mapperName(g.name, lv.name)
	p.Summary = fmt.Sprintf("Make logical volume %s/%s larger by %s", g.name, lv.name, fmtSize(size))
	p.Before = fmt.Sprintf("%s is %s; group %s has %s free", lv.name, fmtSize(lv.size), g.name, fmtSize(g.free))
	p.After = fmt.Sprintf("%s is %s; group %s has %s free", lv.name, fmtSize(lv.size+size), g.name, fmtSize(g.free-size))
	p.Ids = append(p.Ids, fmt.Sprintf("%s/%s is %s (%d bytes)", g.name, lv.name, fmtSize(lv.size), lv.size))
	flag := ""
	if req.GetGrowFs() {
		flag = "-r "
		r = append(r, lvmGrowFsRefusals(ctx, e, dev)...)
	} else if fsType(ctx, e, dev) != "" {
		p.Warnings = append(p.Warnings, "The file system on this volume keeps its size: it does not use the new space until it is grown too.")
	}
	p.Steps = []string{fmt.Sprintf("lvextend %s-L +%db %s/%s", flag, size, g.name, lv.name), "read the volume back and check its size"}
	if req.GetGrowFs() {
		p.Steps = append(p.Steps[:1], "the file system is grown to fill the volume (lvextend -r), and that cannot be undone", p.Steps[1])
	}
	p.Warnings = append(p.Warnings, "Making a volume larger cannot be undone from here: reducing one can lose data, so it is not offered. If the file system cannot be grown after the volume was made larger, the volume stays larger and the error says so.")
	p.NeedsAck = true
	return r
}

// fsType is the file system type blkid finds on a device, or "".
func fsType(ctx context.Context, e sysEnv, dev string) string {
	if !e.has("blkid") {
		return ""
	}
	out, err := e.run(ctx, "blkid", "-p", "-o", "value", "-s", "TYPE", dev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// lvmGrowFsRefusals checks that the file system on a volume is one that lvextend -r can grow.
func lvmGrowFsRefusals(ctx context.Context, e sysEnv, dev string) []string {
	t := fsType(ctx, e, dev)
	mounted := len(newStorageContext(e).mounts[dev]) > 0 || len(newStorageContext(e).mounts[resolveDevPath(e, dev)]) > 0
	switch t {
	case "ext2", "ext3", "ext4":
		if !e.has("resize2fs") {
			return []string{"resize2fs is not installed, so the file system cannot be grown"}
		}
	case "xfs":
		if !e.has("xfs_growfs") {
			return []string{"xfs_growfs is not installed, so the file system cannot be grown"}
		}
		if !mounted {
			return []string{"an xfs file system is grown only while it is mounted; mount it first, or leave the file system as it is"}
		}
	case "":
		return []string{"no file system was found on the volume, so there is nothing to grow; leave \"grow the file system\" off"}
	default:
		return []string{fmt.Sprintf("a %s file system is not grown from here; leave \"grow the file system\" off", t)}
	}
	if !e.has("fsadm") {
		return []string{"fsadm (part of lvm2) is not installed, so the file system cannot be grown"}
	}
	return nil
}

func resolveDevPath(e sysEnv, dev string) string { return "/dev/" + resolveDev(e, dev) }

// applyLvm checks the request against a fresh plan, plans again under the disk lock and then makes the change.
func applyLvm(ctx context.Context, e sysEnv, req *pb.LvmRequest) (*pb.LvmResult, error) {
	p, err := planLvm(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if len(p.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "LVM is not changed: "+strings.Join(p.Refusals, "; "))
	}
	if !req.GetAck() {
		return nil, status.Error(codes.InvalidArgument, "confirm the plan first")
	}
	if req.GetPlanDigest() != p.Digest {
		return nil, status.Error(codes.FailedPrecondition, "the node changed since you looked, read the plan again")
	}
	release, busy := diskWorkStart("an LVM change on " + p.Vg)
	if busy != "" {
		return nil, status.Error(codes.FailedPrecondition, busy+" is running right now; wait for it to finish")
	}
	defer release()
	again, err := planLvm(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if again.Digest != p.Digest || len(again.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "the node changed just before it would have been written, so nothing was written; read the plan again")
	}
	wctx, cancel := context.WithTimeout(ctx, lvmWait)
	defer cancel()
	res := &pb.LvmResult{Action: p.Action, Vg: p.Vg, Lv: p.Lv, Summary: p.Summary}
	switch p.Action {
	case "createvg":
		return res, applyCreateVg(wctx, e, req, res)
	case "createlv":
		return res, applyCreateLv(wctx, e, req, p, res)
	}
	return res, applyExtendLv(wctx, e, req, p, res)
}

// lvmRun runs one command and records it as a step; its output, trimmed to a line, is the reason when it fails.
func lvmRun(ctx context.Context, e sysEnv, res *pb.LvmResult, name string, args ...string) error {
	out, err := e.runWide(ctx, name, args...)
	res.Steps = append(res.Steps, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	if err != nil {
		return fmt.Errorf("%s failed: %v: %s", name, err, strings.TrimSpace(firstLine(string(out), nil)))
	}
	return nil
}

func applyCreateVg(ctx context.Context, e sysEnv, req *pb.LvmRequest, res *pb.LvmResult) error {
	devs := append([]string{}, req.GetDevices()...)
	sort.Strings(devs)
	fail := func(err error) error {
		res.Steps = append(res.Steps, "the change failed: "+err.Error())
		ctx, cancel := cleanUpContext(ctx, lvmWait)
		defer cancel()
		undoCreateVg(ctx, e, req.GetVg(), devs, res)
		return status.Errorf(codes.Internal, "the volume group was not made (%v); what had been made here was taken away again", err)
	}
	for _, d := range devs {
		if err := lvmRun(ctx, e, res, "pvcreate", d); err != nil {
			return fail(err)
		}
	}
	if err := lvmRun(ctx, e, res, "vgcreate", append([]string{req.GetVg()}, devs...)...); err != nil {
		return fail(err)
	}
	g, err := lvmGroups(ctx, e)
	if err == nil && findGroup(g, req.GetVg()) == nil {
		err = fmt.Errorf("the group is not listed after it was made")
	}
	if err != nil {
		return fail(err)
	}
	res.Steps = append(res.Steps, "read the group back: it exists")
	return nil
}

// lvmPhysical is one physical volume as pvs shows it: the group it belongs to, "" when it has none.
func lvmPhysical(ctx context.Context, e sysEnv) (map[string]string, error) {
	rows, ok := lvmRows(ctx, e, "pvs", "pv_name,vg_name", func(x lvmReport) []map[string]string { return x.Report[0].PV })
	if !ok {
		return nil, fmt.Errorf("the LVM tools did not answer")
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r["pv_name"]] = r["vg_name"]
	}
	return out, nil
}

// undoCreateVg takes away what a failed createvg made, and only that: the group is removed only when it is
// provably the one made here (its physical volumes are exactly these devices) and has no volumes, so a group that
// someone else made under the same name in the meantime is never touched; a device is cleared only when it is a
// physical volume that belongs to no group. What could not be proved is left, and a step says so.
func undoCreateVg(ctx context.Context, e sysEnv, vg string, devs []string, res *pb.LvmResult) {
	groups, gerr := lvmGroups(ctx, e)
	pvs, perr := lvmPhysical(ctx, e)
	lvs, lerr := lvmVolumes(ctx, e)
	if gerr != nil || perr != nil || lerr != nil {
		res.Steps = append(res.Steps, "could not read LVM to see what was made, so nothing was taken away; check "+vg+" and the devices by hand")
		return
	}
	if findGroup(groups, vg) != nil {
		ours := true
		for pv, g := range pvs {
			if g == vg && !contains(devs, pv) {
				ours = false
			}
		}
		for _, d := range devs {
			if pvs[d] != vg {
				ours = false
			}
		}
		for _, l := range lvs {
			if l.vg == vg {
				ours = false
			}
		}
		if !ours {
			res.Steps = append(res.Steps, "the group "+vg+" is not exactly the one made here, so it was left alone")
			return
		}
		if err := lvmRun(ctx, e, res, "vgremove", "--yes", vg); err != nil {
			res.Steps = append(res.Steps, "the group could not be removed again: "+err.Error())
			return
		}
		pvs, perr = lvmPhysical(ctx, e)
		if perr != nil {
			res.Steps = append(res.Steps, "could not read LVM again, so the devices were left as they are")
			return
		}
	}
	for _, d := range devs {
		if g, isPv := pvs[d]; isPv && g == "" {
			_ = lvmRun(ctx, e, res, "pvremove", "--yes", d)
		}
	}
	res.Undone = true
}

func applyCreateLv(ctx context.Context, e sysEnv, req *pb.LvmRequest, p *pb.LvmPlan, res *pb.LvmResult) error {
	fail := func(err error) error {
		res.Steps = append(res.Steps, "the change failed: "+err.Error())
		// lvcreate may fail after it made the volume, so look before taking anything away.
		ctx, cancel := cleanUpContext(ctx, lvmWait)
		defer cancel()
		lvs, lerr := lvmVolumes(ctx, e)
		if lerr != nil || findVolume(lvs, req.GetVg(), req.GetLv()) != nil {
			if rerr := lvmRun(ctx, e, res, "lvremove", "--yes", req.GetVg()+"/"+req.GetLv()); rerr != nil {
				return status.Errorf(codes.Internal, "the volume was not made (%v) and could not be removed again (%v): remove it with lvremove %s/%s", err, rerr, req.GetVg(), req.GetLv())
			}
			res.Undone = true
		}
		return status.Errorf(codes.Internal, "the volume was not made (%v); what had been made was taken away again", err)
	}
	if err := lvmRun(ctx, e, res, "lvcreate", "--yes", "-n", req.GetLv(), "-L", fmt.Sprintf("%db", p.SizeBytes), req.GetVg()); err != nil {
		return fail(err)
	}
	if fs := req.GetFstype(); fs != "" {
		if err := lvmRun(ctx, e, res, "mkfs."+fs, "-q", mapperName(req.GetVg(), req.GetLv())); err != nil {
			return fail(err)
		}
	}
	lvs, err := lvmVolumes(ctx, e)
	if err == nil {
		l := findVolume(lvs, req.GetVg(), req.GetLv())
		switch {
		case l == nil:
			err = fmt.Errorf("the volume is not listed after it was made")
		case l.size != p.SizeBytes:
			err = fmt.Errorf("the volume is %d bytes, expected %d", l.size, p.SizeBytes)
		}
	}
	if err != nil {
		return fail(err)
	}
	res.Steps = append(res.Steps, "read the volume back: it has the planned size")
	return nil
}

func applyExtendLv(ctx context.Context, e sysEnv, req *pb.LvmRequest, p *pb.LvmPlan, res *pb.LvmResult) error {
	lvs, err := lvmVolumes(ctx, e)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	before := findVolume(lvs, req.GetVg(), req.GetLv())
	if before == nil {
		return status.Error(codes.FailedPrecondition, "the volume is gone, read the plan again")
	}
	args := []string{"-L", fmt.Sprintf("+%db", p.SizeBytes), req.GetVg() + "/" + req.GetLv()}
	if req.GetGrowFs() {
		args = append([]string{"-r"}, args...)
	}
	if err := lvmRun(ctx, e, res, "lvextend", args...); err != nil {
		after, aerr := lvmVolumes(ctx, e)
		if l := findVolume(after, req.GetVg(), req.GetLv()); aerr == nil && l != nil && l.size > before.size {
			return status.Errorf(codes.Internal, "the volume was made larger (now %d bytes) but %v. It stays larger: reducing a volume can lose data, so it is not done from here", l.size, err)
		}
		return status.Errorf(codes.Internal, "the volume was not made larger (%v)", err)
	}
	after, err := lvmVolumes(ctx, e)
	if err == nil {
		l := findVolume(after, req.GetVg(), req.GetLv())
		switch {
		case l == nil:
			err = fmt.Errorf("the volume is not listed after it was extended")
		case l.size != before.size+p.SizeBytes:
			err = fmt.Errorf("the volume is %d bytes, expected %d", l.size, before.size+p.SizeBytes)
		}
	}
	if err != nil {
		return status.Errorf(codes.Internal, "the volume was extended but could not be checked afterwards (%v); it stays as it is", err)
	}
	res.Steps = append(res.Steps, "read the volume back: it has the planned size")
	return nil
}

// PlanLvm says what an LVM change would do and whether it is allowed. Nothing is written.
func (s *AgentService) PlanLvm(ctx context.Context, req *pb.LvmRequest) (*pb.LvmPlan, error) {
	return planLvm(ctx, realSysEnv(), req)
}

// ApplyLvm makes one LVM change after the plan was confirmed.
func (s *AgentService) ApplyLvm(ctx context.Context, req *pb.LvmRequest) (*pb.LvmResult, error) {
	return applyLvm(ctx, realSysEnv(), req)
}

// cleanUpContext gives the clean-up after a failed change its own time. The change may have failed because the time
// for it ran out, and a command given a context that has run out does not run, so the clean-up would do nothing.
func cleanUpContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}
