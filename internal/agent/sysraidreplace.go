package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Replacing a member and saving an array in mdadm.conf.
//
// A replace copies a working member onto a new device while the array keeps running with all its redundancy, then
// marks the old member failed. It is the safe way to swap a disk that is about to fail, which is why a plain
// "take out, add" is not what is offered for a healthy member. The copy can take hours; it runs in the kernel and
// the plan says so. Saving writes one marked line to mdadm.conf, so the array comes back under the same name.

func planRaidReplace(ctx context.Context, e sysEnv, p *pb.RaidPlan, req *pb.RaidRequest, st *raidState) []string {
	var r []string
	if _, ok := raidLevels[st.level]; !ok {
		return []string{fmt.Sprintf("%s is %s; a member is replaced only in raid1, raid5, raid6 and raid10", st.name, st.level)}
	}
	var old *pb.RaidMember
	for _, x := range st.members {
		if x.Device == req.GetDevice() {
			old = x
		}
		if x.Device == req.GetNewDevice() {
			r = append(r, fmt.Sprintf("%s is already a member of %s", req.GetNewDevice(), st.name))
		}
	}
	if old == nil {
		return append(r, fmt.Sprintf("%s is not a member of %s", req.GetDevice(), st.name))
	}
	if !strings.Contains(old.State, "in_sync") {
		r = append(r, fmt.Sprintf("%s is %s, not a working member; take it out and add a spare instead", old.Device, old.State))
	}
	if st.syncAction != "idle" {
		r = append(r, fmt.Sprintf("%s is busy (%s); wait for that to finish before replacing a member", st.name, st.syncAction))
	}
	if st.degraded() {
		r = append(r, fmt.Sprintf("%s is missing a member; add a spare to rebuild it first. A replace needs every member present", st.name))
	}
	nd := req.GetNewDevice()
	if !reFormatDevice.MatchString(nd) || strings.Contains(nd, "..") {
		return append(r, fmt.Sprintf("%q is not a device name such as /dev/sdc1", nd))
	}
	size, why := lvmDeviceUnused(ctx, e, &p.Ids, nd)
	r = append(r, why...)
	if need := sysfsInt(e, fmt.Sprintf("%s/%s/md/component_size", sysBlockDir, st.name)) * 1024; need <= 0 {
		r = append(r, fmt.Sprintf("the size of the members of %s could not be read, so whether %s is big enough cannot be checked", st.name, nd))
	} else if size > 0 && size < need {
		r = append(r, fmt.Sprintf("%s is %s, smaller than the %s each member of %s gives", nd, fmtSize(size), fmtSize(need), st.name))
	}
	p.Ids = append(p.Ids, fmt.Sprintf("%s is a member of %s in state %s, slot %d", old.Device, st.name, old.State, old.Slot))
	p.Summary = fmt.Sprintf("Replace %s with %s in %s", old.Device, nd, st.name)
	p.Before = fmt.Sprintf("%s (%s): %d of %d members working, %s one of them", st.name, st.level, raidActive(st, ""), st.disks, old.Device)
	p.After = fmt.Sprintf("%s copies %s onto %s while it keeps running; when the copy is done %s is marked failed and stays listed until it is taken out", st.name, old.Device, nd, old.Device)
	p.Warnings = append(p.Warnings,
		fmt.Sprintf("Anything on %s is lost: RAID metadata is written to it.", nd),
		"The copy runs in the background and can take hours. The array keeps every member until it is done, so it stays redundant, but it is slower meanwhile. Do not power the node off before the sync ends.")
	p.Steps = []string{
		fmt.Sprintf("mdadm /dev/%s --add %s", st.name, nd),
		fmt.Sprintf("mdadm /dev/%s --replace %s --with %s", st.name, old.Device, nd),
		"read the array back and check that the copy has started",
	}
	return r
}

// degraded says whether the array has fewer working members than devices it should have.
func (st *raidState) degraded() bool { return int64(raidActive(st, "")) < st.disks }

func applyRaidReplace(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	arr, old, nd := "/dev/"+req.GetArray(), req.GetDevice(), req.GetNewDevice()
	if err := raidRun(ctx, e, res, arr, "--add", nd); err != nil {
		return status.Errorf(codes.Internal, "the new device was not added (%v)", err)
	}
	if err := raidRun(ctx, e, res, arr, "--replace", old, "--with", nd); err != nil {
		// The device is a spare that was added just now: take it out again, but only while it still is one.
		cctx, cancel := cleanUpContext(ctx, raidWait)
		defer cancel()
		for _, m := range raidMembers(e, req.GetArray()) {
			if m.Device == nd && m.State == "spare" {
				if rerr := raidRun(cctx, e, res, arr, "--remove", nd); rerr == nil {
					res.Undone = true
				}
			}
		}
		return status.Errorf(codes.Internal, "the replace did not start (%v); the array is as it was%s", err, map[bool]string{true: "", false: ", except that " + nd + " was added as a spare and could not be taken out again"}[res.Undone])
	}
	listed := false
	for _, m := range raidMembers(e, req.GetArray()) {
		if m.Device == nd {
			listed = true
		}
	}
	if !listed {
		return status.Errorf(codes.Internal, "mdadm accepted the replace but %s does not list %s", req.GetArray(), nd)
	}
	res.Steps = append(res.Steps, fmt.Sprintf("read the array back: %s is a member and the copy from %s is running (sync %s)", nd, old, raidSysfs(e, req.GetArray(), "sync_action")))
	return nil
}

// mdadm.conf: one marked line per array saved from here.

const raidConfMarker = "# pi-controller"

var reRaidArrayLine = regexp.MustCompile(`^ARRAY [A-Za-z0-9_./:-]+( [A-Za-z0-9_.-]+=[A-Za-z0-9_.:@+-]+)*$`)
var reRaidUUID = regexp.MustCompile(`UUID=([0-9a-fA-F:]+)`)

// raidConfPath is the file mdadm reads here: the Debian-style one when /etc/mdadm exists, else the one in /etc.
func raidConfPath(e sysEnv) string {
	for _, p := range []string{"/etc/mdadm/mdadm.conf", "/etc/mdadm.conf"} {
		if pathExists(e.fs.path(p)) {
			return p
		}
	}
	if pathExists(e.fs.path("/etc/mdadm")) {
		return "/etc/mdadm/mdadm.conf"
	}
	return "/etc/mdadm.conf"
}

// raidConfLine asks mdadm for the ARRAY line of a running array and checks it is one plain line.
func raidConfLine(ctx context.Context, e sysEnv, name string) (line, uuid string, err error) {
	out, err := e.run(ctx, "mdadm", "--detail", "--brief", "/dev/"+name)
	if err != nil {
		return "", "", fmt.Errorf("mdadm could not describe %s: %v", name, err)
	}
	line = strings.TrimSpace(string(out))
	if strings.ContainsAny(line, "\n\r") || !reRaidArrayLine.MatchString(line) {
		return "", "", fmt.Errorf("mdadm described %s in a form that is not saved from here", name)
	}
	m := reRaidUUID.FindStringSubmatch(line)
	if m == nil {
		return "", "", fmt.Errorf("mdadm gave no UUID for %s", name)
	}
	// mdadm prints /dev/mdN when the array's name belongs to another host; the name it was made with is the stable
	// one, and it is the link in /dev/md that points here.
	if f := strings.Fields(line); f[1] == "/dev/"+name {
		if stable := raidStableName(e, name); stable != "" {
			f[1] = "/dev/md/" + stable
			line = strings.Join(f, " ")
		}
	}
	return line, strings.ToLower(strings.ReplaceAll(m[1], ":", "")), nil
}

// raidStableName is the name in /dev/md that points to this array, if there is exactly one.
func raidStableName(e sysEnv, name string) string {
	ents, _ := os.ReadDir(e.fs.path("/dev/md"))
	found := ""
	for _, en := range ents {
		if t, err := os.Readlink(e.fs.path("/dev/md/" + en.Name())); err == nil && filepath.Base(t) == name && reRaidName.MatchString(en.Name()) {
			if found != "" {
				return ""
			}
			found = en.Name()
		}
	}
	return found
}

// raidConfEntries groups the lines of mdadm.conf into entries: a line that starts with a space or a tab continues the
// one before it. Each entry keeps its own lines, so it is copied unchanged.
func raidConfEntries(old []byte) [][]string {
	var out [][]string
	for _, l := range strings.SplitAfter(string(old), "\n") {
		if l == "" {
			continue
		}
		if n := len(out); n > 0 && (l[0] == ' ' || l[0] == '\t') && strings.TrimSpace(l) != "" && !strings.HasPrefix(strings.TrimSpace(l), "#") {
			out[n-1] = append(out[n-1], l)
			continue
		}
		out = append(out, []string{l})
	}
	return out
}

// raidConfNew works out the file as it would be: our line for this array added or replaced. It says why not when the
// array is already listed some other way, including by an entry that continues over several lines.
func raidConfNew(old []byte, line, uuid string) (out []byte, same bool, refusal string) {
	var b strings.Builder
	replaced := false
	for _, entry := range raidConfEntries(old) {
		t := strings.TrimSpace(strings.Join(entry, " "))
		if strings.HasPrefix(t, "ARRAY") {
			if m := reRaidUUID.FindStringSubmatch(t); m != nil && strings.ToLower(strings.ReplaceAll(m[1], ":", "")) == uuid {
				if len(entry) > 1 || !strings.HasSuffix(t, raidConfMarker) {
					return nil, false, "this array is already listed in mdadm.conf by hand; it is left as it is"
				}
				if strings.TrimSpace(strings.TrimSuffix(t, raidConfMarker)) == line {
					return nil, true, ""
				}
				b.WriteString(line + " " + raidConfMarker + "\n")
				replaced = true
				continue
			}
			if f := strings.Fields(t); len(f) > 1 && f[1] == strings.Fields(line)[1] {
				return nil, false, fmt.Sprintf("mdadm.conf already has an ARRAY line for %s that is a different array; it is left as it is", f[1])
			}
		}
		for _, l := range entry {
			b.WriteString(l)
		}
	}
	if !replaced {
		if s := b.String(); s != "" && !strings.HasSuffix(s, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(line + " " + raidConfMarker + "\n")
	}
	return []byte(b.String()), false, ""
}

// raidConfBootNote says what the saved line does not do: the boot image keeps its own copy of the file.
const raidConfBootNote = "The boot image is not rebuilt from here. On Debian, Ubuntu and Raspberry Pi OS the initramfs holds its own copy of mdadm.conf and assembles the arrays it finds before the copy on the root file system is read, so an array it assembles as md127 keeps that name until the image is rebuilt (update-initramfs -u; dracut --force on Fedora-style systems)."

func planRaidSaveConf(ctx context.Context, e sysEnv, p *pb.RaidPlan, st *raidState) []string {
	line, uuid, err := raidConfLine(ctx, e, st.name)
	if err != nil {
		return []string{err.Error()}
	}
	path := raidConfPath(e)
	old, rerr := os.ReadFile(e.fs.path(path))
	if rerr != nil && !os.IsNotExist(rerr) {
		return []string{fmt.Sprintf("%s could not be read (%v), so it is not changed", path, rerr)}
	}
	_, same, why := raidConfNew(old, line, uuid)
	if why != "" {
		return []string{why}
	}
	p.Ids = append(p.Ids, line)
	p.Summary = fmt.Sprintf("Save %s in %s (the boot image is not rebuilt)", st.name, path)
	p.Before = fmt.Sprintf("%s is not saved from here", st.name)
	p.After = fmt.Sprintf("%s has this line in %s; once the boot image is rebuilt it keeps the name in the line after a restart", st.name, path)
	p.Steps = []string{"write the line below, ending in the Pi Controller marker, and leave every other line as it is", "read the file back and check it"}
	p.Warnings = append(p.Warnings, raidConfBootNote, "A line that does not match the array is ignored by mdadm, so a wrong line cannot stop the node from booting.")
	if same {
		return []string{"this array is already saved from here with the same line; nothing to do"}
	}
	return nil
}

func applyRaidSaveConf(ctx context.Context, e sysEnv, req *pb.RaidRequest, res *pb.RaidResult) error {
	line, uuid, err := raidConfLine(ctx, e, req.GetArray())
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	path := raidConfPath(e)
	old, rerr := os.ReadFile(e.fs.path(path))
	existed := rerr == nil
	if rerr != nil && !os.IsNotExist(rerr) {
		return status.Errorf(codes.Internal, "%s could not be read (%v)", path, rerr)
	}
	out, _, why := raidConfNew(old, line, uuid)
	if why != "" || out == nil {
		return status.Error(codes.FailedPrecondition, "mdadm.conf is not changed: "+why)
	}
	mode := os.FileMode(0o644)
	if fi, serr := os.Stat(e.fs.path(path)); serr == nil {
		mode = fi.Mode().Perm()
	}
	if err := atomicWrite(e.fs.path(path), out, mode); err != nil {
		return status.Errorf(codes.Internal, "%s was not written (%v)", path, err)
	}
	res.Steps = append(res.Steps, "wrote the line for "+req.GetArray()+" to "+path)
	if got, gerr := os.ReadFile(e.fs.path(path)); gerr != nil || string(got) != string(out) {
		// It does not read back as written: put back what was there.
		if existed {
			_ = atomicWrite(e.fs.path(path), old, mode)
		} else {
			_ = os.Remove(e.fs.path(path))
		}
		res.Undone = true
		return status.Errorf(codes.Internal, "%s does not read back as written; it was put back as it was", path)
	}
	res.Steps = append(res.Steps, "read the file back: it is as planned", "the line is saved, but the boot image was not rebuilt, so the name may not hold after a restart until it is: rebuild it with update-initramfs -u (dracut --force on Fedora-style systems)")
	return nil
}
