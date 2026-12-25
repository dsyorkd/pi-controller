package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// RAID (md) changes: make an array from unused partitions, add a spare, take a member out, replace a member, save an
// array in mdadm.conf, stop an array.
//
// Making an array overwrites each member's start with RAID metadata, so it is held to the same rules as a format:
// the partitions must show nothing on them, the ids and sizes are in the plan, and the tick is bound to that plan.
// Never offered: reshape or a change of level, assembling by force, and anything on the array that holds the root
// file system.

var (
	reRaidName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	reRaidArray = regexp.MustCompile(`^md[0-9]+$`)
)

// raidLevels says how many devices a level needs at least, and how many failures it can stand.
var raidLevels = map[string]struct{ min, tolerates int }{
	"raid1": {2, 1}, "raid5": {3, 1}, "raid6": {4, 2}, "raid10": {4, 1},
}

const maxRaidDevices = 8

// raidWait bounds one mdadm command; a variable for tests.
var raidWait = 2 * time.Minute

// raidState is one array as sysfs shows it.
type raidState struct {
	name        string // md0
	level       string
	disks       int64
	syncAction  string
	arrayState  string
	members     []*pb.RaidMember
	mounts      []string
	holders     []string
	holdsRoot   bool
	swap        bool
	openBy      []string
	openNote    string
	listedFstab string
}

func readRaidState(ctx context.Context, e sysEnv, name string) (*raidState, error) {
	if !pathExists(e.fs.path(filepath.Join(sysBlockDir, name, "md"))) {
		return nil, fmt.Errorf("there is no array %s", name)
	}
	sc := newStorageContext(e)
	// A count outside what an array can have is read as none, so a bad file cannot make a wrong number of members.
	disks := sysfsInt(e, filepath.Join(sysBlockDir, name, "md", "raid_disks"))
	if disks < 0 || disks > 4096 {
		disks = 0
	}
	st := &raidState{name: name, level: raidSysfs(e, name, "level"), disks: disks,
		syncAction: raidSysfs(e, name, "sync_action"), arrayState: raidSysfs(e, name, "array_state"), members: raidMembers(e, name),
		mounts: sc.mounts["/dev/"+name], holders: holderNames(e, name), holdsRoot: sc.root[name], swap: sc.swaps["/dev/"+name]}
	st.openBy, st.openNote = openOnDevice(ctx, e, "/dev/"+name)
	if d, err := readFormatDisk(ctx, e, "/dev/"+name); err == nil {
		st.listedFstab = partitionFstabRefusal(e, d, "/dev/"+name)
	} else {
		st.listedFstab = fmt.Sprintf("could not read /dev/%s (%v), so whether it is listed in /etc/fstab was not checked", name, err)
	}
	return st, nil
}

// raidArrayRefusals are the reasons an existing array is left alone, whatever is asked of it.
func raidArrayRefusals(st *raidState) []string {
	var r []string
	if st.holdsRoot {
		r = append(r, fmt.Sprintf("%s holds the root file system, so it is not changed from here", st.name))
	}
	if st.disks <= 0 {
		r = append(r, fmt.Sprintf("the number of devices %s should have could not be read, so what taking a member out would leave cannot be worked out", st.name))
	}
	if st.arrayState == "inactive" || st.arrayState == "" {
		r = append(r, fmt.Sprintf("%s is not running (state %q)", st.name, st.arrayState))
	}
	return r
}

func planRaid(ctx context.Context, e sysEnv, req *pb.RaidRequest) (*pb.RaidPlan, error) {
	action := req.GetAction()
	switch action {
	case "create", "addspare", "remove", "replace", "saveconf", "stop":
	default:
		return nil, status.Error(codes.InvalidArgument, "the action must be create, addspare, remove, replace, saveconf or stop")
	}
	if !e.has("mdadm") {
		return nil, status.Error(codes.FailedPrecondition, "mdadm is not installed, so RAID cannot be changed (the mdadm package)")
	}
	p := &pb.RaidPlan{Action: action, Array: req.GetArray()}
	refusals := lvmCommonRefusals(e)
	switch action {
	case "create":
		if !reRaidName.MatchString(req.GetArray()) {
			return nil, status.Error(codes.InvalidArgument, "the array's name must start with a letter or digit and use only letters, digits, _ and -")
		}
		refusals = append(refusals, planRaidCreate(ctx, e, p, req)...)
	default:
		if !reRaidArray.MatchString(req.GetArray()) {
			return nil, status.Error(codes.InvalidArgument, "the array must be named like md0")
		}
		st, err := readRaidState(ctx, e, req.GetArray())
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		refusals = append(refusals, raidArrayRefusals(st)...)
		switch action {
		case "addspare":
			refusals = append(refusals, planRaidSpare(ctx, e, p, req, st)...)
		case "remove":
			refusals = append(refusals, planRaidRemove(p, req, st)...)
		case "replace":
			refusals = append(refusals, planRaidReplace(ctx, e, p, req, st)...)
		case "saveconf":
			refusals = append(refusals, planRaidSaveConf(ctx, e, p, st)...)
		case "stop":
			refusals = append(refusals, planRaidStop(p, st)...)
		}
	}
	p.Digest = planFingerprint([]string{p.Action, p.Array, fmt.Sprint(p.SizeBytes), p.Summary, p.Before, p.After}, p.Ids, p.Steps)
	sort.Strings(refusals)
	p.Refusals = dedupe(refusals)
	return p, nil
}

// raidArraySize is the size an array of this level would have from members of these sizes: the smallest member counts.
func raidArraySize(level string, sizes []int64) int64 {
	if len(sizes) == 0 {
		return 0
	}
	m := sizes[0]
	for _, s := range sizes {
		if s < m {
			m = s
		}
	}
	n := int64(len(sizes))
	switch level {
	case "raid1":
		return m
	case "raid5":
		return m * (n - 1)
	case "raid6":
		return m * (n - 2)
	case "raid10":
		return m * n / 2
	}
	return 0
}

func planRaidCreate(ctx context.Context, e sysEnv, p *pb.RaidPlan, req *pb.RaidRequest) []string {
	var r []string
	lv, ok := raidLevels[req.GetLevel()]
	if !ok {
		return []string{"the level must be raid1, raid5, raid6 or raid10"}
	}
	devs := req.GetDevices()
	if len(devs) < lv.min || len(devs) > maxRaidDevices {
		return []string{fmt.Sprintf("%s needs between %d and %d partitions", req.GetLevel(), lv.min, maxRaidDevices)}
	}
	if raidKernelName(e, req.GetArray()) != "" {
		r = append(r, fmt.Sprintf("an array named %s exists already", req.GetArray()))
	}
	seen := map[string]bool{}
	var sizes []int64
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
		sizes = append(sizes, size)
		names = append(names, dev)
	}
	sort.Strings(names)
	p.SizeBytes = raidArraySize(req.GetLevel(), sizes)
	p.Summary = fmt.Sprintf("Make the %s array %s from %s", req.GetLevel(), req.GetArray(), strings.Join(names, ", "))
	p.Before = fmt.Sprintf("%s: not used by RAID", strings.Join(names, ", "))
	p.After = fmt.Sprintf("%s array %s of about %s; it starts to sync the members right away", req.GetLevel(), req.GetArray(), fmtSize(p.SizeBytes))
	p.Warnings = append(p.Warnings,
		"RAID metadata is written to the start of each partition. The partitions show no file system, but they may still hold data from before: anything there is overwritten and lost. Compare the ids below with the disks you mean.",
		"The array is made at once and then syncs for as long as the members are big (hours for large disks); it can be used meanwhile, more slowly. It is not mounted and not added to /etc/fstab or mdadm.conf.")
	if len(sizes) > 0 {
		for _, s := range sizes {
			if s != sizes[0] {
				p.Warnings = append(p.Warnings, "The members differ in size, so the smallest one decides how much of each is used.")
				break
			}
		}
	}
	p.Steps = []string{fmt.Sprintf("mdadm --create /dev/md/%s --run --metadata=1.2 --level=%s --raid-devices=%d --name=%s %s", req.GetArray(),
		strings.TrimPrefix(req.GetLevel(), "raid"), len(names), req.GetArray(), strings.Join(names, " ")), "read the array back and check its level and members",
		"If a step fails and the array is provably the one made here, it is stopped and the members' RAID metadata is erased again."}
	return r
}

func planRaidSpare(ctx context.Context, e sysEnv, p *pb.RaidPlan, req *pb.RaidRequest, st *raidState) []string {
	var r []string
	if _, ok := raidLevels[st.level]; !ok {
		r = append(r, fmt.Sprintf("%s is %s; a spare is added only to raid1, raid5, raid6 and raid10", st.name, st.level))
	}
	dev := req.GetDevice()
	if !reFormatDevice.MatchString(dev) || strings.Contains(dev, "..") {
		return append(r, fmt.Sprintf("%q is not a device name such as /dev/sdb1", dev))
	}
	size, why := lvmDeviceUnused(ctx, e, &p.Ids, dev)
	r = append(r, why...)
	p.Summary = fmt.Sprintf("Add %s to %s as a spare", dev, st.name)
	p.Before = fmt.Sprintf("%s (%s): %d members", st.name, st.level, len(st.members))
	p.After = fmt.Sprintf("%s has %s as a spare, ready to take over when a member fails", st.name, dev)
	p.Warnings = append(p.Warnings, fmt.Sprintf("RAID metadata is written to the start of %s (%s); whatever was there is lost. If the array is already missing a member, the spare is used to rebuild it at once.", dev, fmtSize(size)))
	p.Steps = []string{fmt.Sprintf("mdadm /dev/%s --add %s", st.name, dev), "read the array back and check the device is a member"}
	return r
}

// raidActive counts the members that hold data now, leaving out one device.
func raidActive(st *raidState, except string) int {
	n := 0
	for _, m := range st.members {
		if m.Device != except && strings.Contains(m.State, "in_sync") {
			n++
		}
	}
	return n
}

func planRaidRemove(p *pb.RaidPlan, req *pb.RaidRequest, st *raidState) []string {
	var r []string
	lv, ok := raidLevels[st.level]
	if !ok {
		return []string{fmt.Sprintf("%s is %s; a member is taken out only of raid1, raid5, raid6 and raid10", st.name, st.level)}
	}
	var m *pb.RaidMember
	for _, x := range st.members {
		if x.Device == req.GetDevice() {
			m = x
		}
	}
	if m == nil {
		return []string{fmt.Sprintf("%s is not a member of %s", req.GetDevice(), st.name)}
	}
	if st.syncAction != "idle" {
		r = append(r, fmt.Sprintf("%s is busy (%s); wait for that to finish before taking a member out", st.name, st.syncAction))
	}
	active := raidActive(st, m.Device)
	if need := st.disks - int64(lv.tolerates); strings.Contains(m.State, "in_sync") && int64(active) < need {
		r = append(r, fmt.Sprintf("taking %s out would leave %d working members of %d; %s needs at least %d, or the array is lost", m.Device, active, st.disks, st.level, need))
	}
	p.Ids = append(p.Ids, fmt.Sprintf("%s is a member of %s in state %s, slot %d", m.Device, st.name, m.State, m.Slot))
	p.Summary = fmt.Sprintf("Take %s out of %s", m.Device, st.name)
	p.Before = fmt.Sprintf("%s (%s): %d of %d members working", st.name, st.level, raidActive(st, ""), st.disks)
	p.After = fmt.Sprintf("%s without %s: %d of %d members working", st.name, m.Device, active, st.disks)
	p.Warnings = append(p.Warnings, "The array runs without this member until a spare or a new device is added; it is slower and a second failure may lose data. The member's RAID metadata stays on it, so it is not mistaken for a blank device.")
	p.Steps = []string{fmt.Sprintf("mdadm /dev/%s --fail %s", st.name, m.Device), fmt.Sprintf("mdadm /dev/%s --remove %s", st.name, m.Device), "read the array back and check the device is gone from it"}
	return r
}

func planRaidStop(p *pb.RaidPlan, st *raidState) []string {
	var r []string
	if len(st.mounts) > 0 {
		r = append(r, fmt.Sprintf("%s is mounted at %s; unmount it first", st.name, strings.Join(st.mounts, ", ")))
	}
	if len(st.holders) > 0 {
		r = append(r, fmt.Sprintf("%s is used by %s", st.name, strings.Join(st.holders, ", ")))
	}
	if st.listedFstab != "" {
		r = append(r, st.listedFstab)
	}
	if st.swap {
		r = append(r, fmt.Sprintf("%s is used as swap; turn the swap off first", st.name))
	}
	if len(st.openBy) > 0 {
		r = append(r, fmt.Sprintf("%s is open by %s", st.name, strings.Join(st.openBy, ", ")))
	} else if st.openNote != "" {
		r = append(r, st.openNote)
	}
	p.Summary = fmt.Sprintf("Stop the array %s", st.name)
	p.Before = fmt.Sprintf("%s (%s) is running with %d members", st.name, st.level, len(st.members))
	p.After = fmt.Sprintf("%s is stopped; its members keep their data and RAID metadata", st.name)
	p.Warnings = append(p.Warnings, "A stopped array is not started again by this page; mdadm --assemble on the node brings it back.")
	p.Steps = []string{fmt.Sprintf("mdadm --stop /dev/%s", st.name), "check the array is gone"}
	return r
}

func applyRaid(ctx context.Context, e sysEnv, req *pb.RaidRequest) (*pb.RaidResult, error) {
	p, err := planRaid(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if len(p.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "RAID is not changed: "+strings.Join(p.Refusals, "; "))
	}
	if !req.GetAck() {
		return nil, status.Error(codes.InvalidArgument, "confirm the plan first")
	}
	if req.GetPlanDigest() != p.Digest {
		return nil, status.Error(codes.FailedPrecondition, "the node changed since you looked, read the plan again")
	}
	release, busy := diskWorkStart("a RAID change on " + req.GetArray())
	if busy != "" {
		return nil, status.Error(codes.FailedPrecondition, busy+" is running right now; wait for it to finish")
	}
	defer release()
	again, err := planRaid(ctx, e, req)
	if err != nil {
		return nil, err
	}
	if again.Digest != p.Digest || len(again.Refusals) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "the node changed just before it would have been written, so nothing was written; read the plan again")
	}
	wctx, cancel := context.WithTimeout(ctx, raidWait)
	defer cancel()
	res := &pb.RaidResult{Action: p.Action, Array: p.Array, Summary: p.Summary}
	switch p.Action {
	case "create":
		return res, applyRaidCreate(wctx, e, req, res)
	case "addspare":
		return res, applyRaidSpare(wctx, e, req, res)
	case "remove":
		return res, applyRaidRemove(wctx, e, req, res)
	case "replace":
		return res, applyRaidReplace(wctx, e, req, res)
	case "saveconf":
		return res, applyRaidSaveConf(wctx, e, req, res)
	}
	return res, applyRaidStop(wctx, e, req, res)
}

func raidRun(ctx context.Context, e sysEnv, res *pb.RaidResult, args ...string) error {
	out, err := e.runWide(ctx, "mdadm", args...)
	res.Steps = append(res.Steps, "mdadm "+strings.Join(args, " "))
	if err != nil {
		return fmt.Errorf("mdadm failed: %v: %s", err, strings.TrimSpace(firstLine(string(out), nil)))
	}
	return nil
}

// raidKernelName is the md name behind /dev/md/<name>, or "".
func raidKernelName(e sysEnv, name string) string {
	// The link itself is read: it names the array even where the device node is not there to follow.
	t, err := os.Readlink(e.fs.path("/dev/md/" + name))
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

func memberSet(members []*pb.RaidMember) []string {
	var out []string
	for _, m := range members {
		out = append(out, m.Device)
	}
	sort.Strings(out)
	return out
}

func applyRaidCreate(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	devs := append([]string{}, req.GetDevices()...)
	sort.Strings(devs)
	path := "/dev/md/" + req.GetArray()
	fail := func(err error) error {
		res.Steps = append(res.Steps, "the change failed: "+err.Error())
		// The clean-up has its own time: the change may have failed because the time for it ran out.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), raidWait)
		defer cancel()
		undoRaidCreate(cctx, e, req.GetArray(), devs, res)
		return status.Errorf(codes.Internal, "the array was not made (%v)", err)
	}
	args := append([]string{"--create", path, "--run", "--metadata=1.2", "--level=" + strings.TrimPrefix(req.GetLevel(), "raid"),
		fmt.Sprintf("--raid-devices=%d", len(devs)), "--name=" + req.GetArray()}, devs...)
	if err := raidRun(ctx, e, res, args...); err != nil {
		return fail(err)
	}
	name := raidKernelName(e, req.GetArray())
	if name == "" {
		return fail(fmt.Errorf("%s does not exist after it was made", path))
	}
	if got := raidSysfs(e, name, "level"); got != req.GetLevel() {
		return fail(fmt.Errorf("the array is %s, expected %s", got, req.GetLevel()))
	}
	if got := memberSet(raidMembers(e, name)); strings.Join(got, ",") != strings.Join(devs, ",") {
		return fail(fmt.Errorf("the array has the members %s, expected %s", strings.Join(got, ", "), strings.Join(devs, ", ")))
	}
	res.Steps = append(res.Steps, fmt.Sprintf("read the array back: %s is %s with the planned members", name, req.GetLevel()))
	return nil
}

// undoRaidCreate takes away what a failed create made, and only that. An array is stopped only when it is provably
// the one made here: it carries the name and its members are exactly these devices. A device's RAID metadata is
// erased only when it shows a RAID signature now, which the plan saw it did not have, and it is not a member of any
// running array. Anything else is left alone and a step says so.
func undoRaidCreate(ctx context.Context, e sysEnv, array string, devs []string, res *pb.RaidResult) {
	if name := raidKernelName(e, array); name != "" {
		got := memberSet(raidMembers(e, name))
		if strings.Join(got, ",") != strings.Join(devs, ",") {
			res.Steps = append(res.Steps, "the array "+array+" is not exactly the one made here, so it was left alone")
			return
		}
		if err := raidRun(ctx, e, res, "--stop", "/dev/"+name); err != nil {
			res.Steps = append(res.Steps, "the array could not be stopped again: "+err.Error())
			return
		}
	}
	cleared := true
	for _, d := range devs {
		switch {
		case raidMemberOfRunning(e, d):
			res.Steps = append(res.Steps, d+" is a member of a running array, so its metadata was left alone")
			cleared = false
		case fsType(ctx, e, d) != "linux_raid_member":
			// nothing was written there
		default:
			if err := raidRun(ctx, e, res, "--zero-superblock", d); err != nil {
				res.Steps = append(res.Steps, "the metadata of "+d+" could not be erased: "+err.Error())
				cleared = false
			}
		}
	}
	res.Undone = cleared
}

// raidMemberOfRunning says whether a device is a member of any array that is running now.
func raidMemberOfRunning(e sysEnv, dev string) bool {
	ents, _ := os.ReadDir(e.fs.path(sysBlockDir))
	for _, en := range ents {
		if !strings.HasPrefix(en.Name(), "md") || !pathExists(e.fs.path(filepath.Join(sysBlockDir, en.Name(), "md"))) {
			continue
		}
		for _, m := range raidMembers(e, en.Name()) {
			if m.Device == dev {
				return true
			}
		}
	}
	return false
}

func applyRaidSpare(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	if err := raidRun(ctx, e, res, "/dev/"+req.GetArray(), "--add", req.GetDevice()); err != nil {
		return status.Errorf(codes.Internal, "the spare was not added (%v)", err)
	}
	for _, m := range raidMembers(e, req.GetArray()) {
		if m.Device == req.GetDevice() {
			res.Steps = append(res.Steps, fmt.Sprintf("read the array back: %s is a member (%s)", m.Device, m.State))
			return nil
		}
	}
	return status.Errorf(codes.Internal, "mdadm accepted the device but %s does not list it as a member", req.GetArray())
}

func applyRaidRemove(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	dev := req.GetDevice()
	if err := raidRun(ctx, e, res, "/dev/"+req.GetArray(), "--fail", dev); err != nil {
		return status.Errorf(codes.Internal, "the member was not taken out (%v)", err)
	}
	if err := raidRun(ctx, e, res, "/dev/"+req.GetArray(), "--remove", dev); err != nil {
		return status.Errorf(codes.Internal, "%s was marked failed but could not be removed (%v); the array runs without it", dev, err)
	}
	for _, m := range raidMembers(e, req.GetArray()) {
		if m.Device == dev {
			return status.Errorf(codes.Internal, "%s is still listed in %s after it was removed", dev, req.GetArray())
		}
	}
	res.Steps = append(res.Steps, "read the array back: the device is gone from it")
	return nil
}

func applyRaidStop(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	if err := raidRun(ctx, e, res, "--stop", "/dev/"+req.GetArray()); err != nil {
		return status.Errorf(codes.Internal, "the array was not stopped (%v)", err)
	}
	if _, err := os.Stat(e.fs.path(filepath.Join(sysBlockDir, req.GetArray(), "md"))); err == nil {
		return status.Errorf(codes.Internal, "%s is still there after it was stopped", req.GetArray())
	}
	res.Steps = append(res.Steps, "checked: the array is gone")
	return nil
}

// PlanRaid says what a RAID change would do and whether it is allowed. Nothing is written.
func (s *AgentService) PlanRaid(ctx context.Context, req *pb.RaidRequest) (*pb.RaidPlan, error) {
	return planRaid(ctx, realSysEnv(), req)
}

// ApplyRaid makes one RAID change after the plan was confirmed.
func (s *AgentService) ApplyRaid(ctx context.Context, req *pb.RaidRequest) (*pb.RaidResult, error) {
	return applyRaid(ctx, realSysEnv(), req)
}
