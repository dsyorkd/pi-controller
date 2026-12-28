package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const mib = int64(1) << 20

const linuxData = "0fc63daf-8483-4772-8e79-3d69d8477de4"

// lvmLab is a node with LVM tools whose state the fake commands keep: groups, volumes and the commands that ran.
type lvmLab struct {
	sysEnv
	mu     sync.Mutex
	vgs    map[string]*lvmGroup
	lvs    []lvmVolume
	parts  map[string]fmtNode // partitions that lsblk knows, by path
	fstype map[string]string  // what blkid finds on a device
	cmds   []string
	failOn string
	open   map[string]string // what fuser prints for a device something has open
	pvs    map[string]string // physical volume -> group, "" for none
	extra  map[string]int64  // how many bytes lvextend really adds, where a test wants it to differ
}

func newLvmLab(t *testing.T) *lvmLab {
	t.Helper()
	l := &lvmLab{vgs: map[string]*lvmGroup{}, parts: map[string]fmtNode{}, fstype: map[string]string{}, pvs: map[string]string{}, open: map[string]string{}, extra: map[string]int64{}}
	l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "fuser", "pvcreate", "vgcreate", "vgremove", "pvremove", "vgs", "lvs", "lvcreate", "lvremove", "lvextend",
		"mkfs.ext4", "mkfs.xfs", "resize2fs", "xfs_growfs", "fsadm"}, nil)
	root := l.fs.root
	writeFile(t, root, "proc/self/mounts", "/dev/mapper/sysvg-root / ext4 rw 0 0\n/dev/sdc1 /srv ext4 rw 0 0\n")
	writeFile(t, root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")
	writeFile(t, root, "etc/fstab", "# nothing\n")
	// The root file system is on the volume group sysvg, which sits on /dev/sda2.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dev/mapper"), 0o755))
	require.NoError(t, os.Symlink("../dm-0", filepath.Join(root, "dev/mapper/sysvg-root")))
	for _, d := range []string{"sdb", "sdb1", "sdb2", "sdc1", "dm-0"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/class/block", d, "holders"), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/class/block/dm-0/slaves"), 0o755))
	require.NoError(t, os.Symlink("../sda2", filepath.Join(root, "sys/class/block/dm-0/slaves/sda2")))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/devices/sda/sda2"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/class/block"), 0o755))
	require.NoError(t, os.Symlink("../../devices/sda/sda2", filepath.Join(root, "sys/class/block/sda2")))
	writeFile(t, root, "sys/devices/sda/sda2/partition", "2\n")
	l.vgs["sysvg"] = &lvmGroup{name: "sysvg", size: 100 * 1024 * mib, free: 0, extent: 4 * mib, attr: "wz--n-"}
	l.lvs = []lvmVolume{{name: "root", vg: "sysvg", size: 100 * 1024 * mib, attr: "-wi-ao----", segtype: "linear"}}
	l.vgs["datavg"] = &lvmGroup{name: "datavg", size: 10 * 1024 * mib, free: 6 * 1024 * mib, extent: 4 * mib, attr: "wz--n-"}
	l.lvs = append(l.lvs, lvmVolume{name: "photos", vg: "datavg", size: 4 * 1024 * mib, attr: "-wi-a-----", segtype: "linear"},
		lvmVolume{name: "snap", vg: "datavg", size: 1 * mib, attr: "swi-a-s---", segtype: "linear"})
	l.parts["/dev/sdb"] = fmtNode{Name: "sdb", Path: "/dev/sdb", Type: "disk", Size: flexInt(4000 * 1024 * mib), Model: "WD Blue", Serial: "WD-9", Tran: "sata"}
	l.parts["/dev/sdb1"] = fmtNode{Name: "sdb1", Path: "/dev/sdb1", Type: "part", PartType: linuxData, Size: flexInt(1000 * 1024 * mib), PartUUID: "pu-1"}
	l.parts["/dev/sdb2"] = fmtNode{Name: "sdb2", Path: "/dev/sdb2", Type: "part", PartType: linuxData, Size: flexInt(500 * 1024 * mib), PartUUID: "pu-2"}
	l.parts["/dev/sdc1"] = fmtNode{Name: "sdc1", Path: "/dev/sdc1", Type: "part", PartType: linuxData, Size: flexInt(500 * 1024 * mib), Fstype: "ext4"}
	l.parts["/dev/sdc"] = fmtNode{Name: "sdc", Path: "/dev/sdc", Type: "disk", Size: flexInt(1000 * 1024 * mib), Serial: "SC-1"}
	l.run = l.fake
	l.runLong = l.fake
	return l
}

func (l *lvmLab) report(kind string, rows []map[string]string) []byte {
	b, _ := json.Marshal(map[string]any{"report": []map[string]any{{kind: rows}}})
	return b
}

func (l *lvmLab) fake(_ context.Context, name string, args ...string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	read := name == "vgs" || name == "lvs" || name == "pvs" || name == "lsblk" || name == "blkid" || name == "fuser"
	if !read {
		l.cmds = append(l.cmds, key)
	}
	if l.failOn != "" && strings.HasPrefix(key, l.failOn) {
		return []byte("  Device /dev/x not found\nsecond line"), errors.New("exit status 5")
	}
	last := args[len(args)-1]
	switch name {
	case "lsblk":
		n, ok := l.parts[last]
		if !ok {
			return nil, errors.New("not a block device")
		}
		b, _ := json.Marshal(map[string]any{"blockdevices": []fmtNode{n}})
		return b, nil
	case "blkid":
		if t, ok := l.fstype[last]; ok && t != "" {
			return []byte(t + "\n"), nil
		}
		if n, ok := l.parts[last]; ok && n.Fstype != "" {
			return []byte(n.Fstype + "\n"), nil
		}
		return nil, errors.New("exit status 2")
	case "fuser":
		if out, ok := l.open[last]; ok {
			return []byte(out), nil
		}
		return nil, errors.New("exit status 1")
	case "vgs":
		var rows []map[string]string
		for _, g := range l.vgs {
			rows = append(rows, map[string]string{"vg_name": g.name, "vg_size": fmt.Sprint(g.size), "vg_free": fmt.Sprint(g.free), "vg_extent_size": fmt.Sprint(g.extent), "vg_attr": g.attr})
		}
		return l.report("vg", rows), nil
	case "lvs":
		var rows []map[string]string
		for _, v := range l.lvs {
			rows = append(rows, map[string]string{"lv_name": v.name, "vg_name": v.vg, "lv_size": fmt.Sprint(v.size), "lv_attr": v.attr, "segtype": v.segtype})
		}
		return l.report("lv", rows), nil
	case "pvs":
		var rows []map[string]string
		for pv, g := range l.pvs {
			rows = append(rows, map[string]string{"pv_name": pv, "vg_name": g})
		}
		return l.report("pv", rows), nil
	case "pvcreate":
		l.pvs[last] = ""
	case "pvremove":
		delete(l.pvs, last)
	case "vgcreate":
		for _, d := range args[1:] {
			l.pvs[d] = args[0]
		}
		l.vgs[args[0]] = &lvmGroup{name: args[0], size: 1500 * 1024 * mib, free: 1500 * 1024 * mib, extent: 4 * mib, attr: "wz--n-"}
	case "vgremove":
		delete(l.vgs, last)
		for pv, g := range l.pvs {
			if g == last {
				l.pvs[pv] = ""
			}
		}
	case "lvcreate":
		var size int64
		fmt.Sscanf(args[argIndex(args, "-L")+1], "%db", &size)
		vg := args[len(args)-1]
		l.lvs = append(l.lvs, lvmVolume{name: args[argIndex(args, "-n")+1], vg: vg, size: size, attr: "-wi-a-----", segtype: "linear"})
		l.vgs[vg].free -= size
	case "lvremove":
		vg, lv, _ := strings.Cut(last, "/")
		for i, v := range l.lvs {
			if v.vg == vg && v.name == lv {
				l.vgs[vg].free += v.size
				l.lvs = append(l.lvs[:i], l.lvs[i+1:]...)
				break
			}
		}
	case "lvextend":
		var size int64
		fmt.Sscanf(args[argIndex(args, "-L")+1], "+%db", &size)
		vg, lv, _ := strings.Cut(last, "/")
		for i := range l.lvs {
			if l.lvs[i].vg == vg && l.lvs[i].name == lv {
				add := size
				if x, ok := l.extra[lv]; ok {
					add = x
				}
				l.lvs[i].size += add
				l.vgs[vg].free -= add
			}
		}
	}
	return nil, nil
}

func argIndex(l []string, s string) int {
	for i, x := range l {
		if x == s {
			return i
		}
	}
	return 0
}

func (l *lvmLab) ran() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.cmds, "\n")
}

func (l *lvmLab) confirmed(t *testing.T, r *pb.LvmRequest) *pb.LvmRequest {
	t.Helper()
	p, err := planLvm(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	r.PlanDigest, r.Ack = p.Digest, true
	return r
}

func TestCreateAGroupOnUnusedPartitionsShowsTheDisksIdsAndWritesNothing(t *testing.T) {
	l := newLvmLab(t)
	p, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb2", "/dev/sdb1"}})
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	require.True(t, p.NeedsAck)
	require.Contains(t, strings.Join(p.Ids, "\n"), `serial "WD-9"`)
	require.Contains(t, strings.Join(p.Ids, "\n"), "/dev/sdb1: ")
	require.Equal(t, int64(1500*1024)*mib, p.SizeBytes)
	require.Equal(t, []string{"pvcreate /dev/sdb1", "pvcreate /dev/sdb2", "vgcreate newvg /dev/sdb1 /dev/sdb2", "read the group back and check it has these physical volumes and nothing else"}, p.Steps)
	require.Empty(t, l.ran(), "a plan writes nothing")
}

func TestCreateAGroupNeedsTheTickAndTheDigestOfThePlanThatWasRead(t *testing.T) {
	l := newLvmLab(t)
	req := &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1"}}
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "confirm the plan")
	req.Ack, req.PlanDigest = true, "stale"
	_, err = applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "changed since you looked")
	require.Empty(t, l.ran())

	req = l.confirmed(t, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1"}})
	res, err := applyLvm(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.False(t, res.Undone)
	require.Equal(t, "pvcreate /dev/sdb1\nvgcreate newvg /dev/sdb1", l.ran())
	require.NotNil(t, l.vgs["newvg"])
}

func TestAPartitionThatIsInUseOrNotAPartitionIsRefused(t *testing.T) {
	l := newLvmLab(t)
	l.parts["/dev/sdb1"] = fmtNode{Name: "sdb1", Path: "/dev/sdb1", Type: "part", PartType: linuxData, Size: flexInt(100 * mib), Fstype: "ext4", Mountpoint: "/mnt/x"}
	for _, c := range []struct {
		devs []string
		want string
	}{
		{[]string{"/dev/sdb1"}, "holds a ext4 signature"},
		{[]string{"/dev/sdb"}, "is a disk; a partition is used"},
		{[]string{"/dev/sdb2", "/dev/sdb2"}, "listed twice"},
		{[]string{"../etc/passwd"}, "is not a device name"},
		{[]string{"/dev/sdc1"}, "is in use: it is mounted at /srv"},
		{nil, "choose between 1 and 8 partitions"},
	} {
		p, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: c.devs})
		require.NoError(t, err)
		require.Contains(t, strings.Join(p.Refusals, "\n"), c.want, c.devs)
	}
	require.Empty(t, l.ran())
}

func TestAPartitionOnTheDiskThatHoldsTheSystemOrAPartitionInFstabIsRefused(t *testing.T) {
	l := newLvmLab(t)
	l.parts["/dev/sda3"] = fmtNode{Name: "sda3", Path: "/dev/sda3", Type: "part", PartType: linuxData, Size: flexInt(100 * mib)}
	l.parts["/dev/sda"] = fmtNode{Name: "sda", Path: "/dev/sda", Type: "disk", Size: flexInt(200 * mib), Serial: "SYS"}
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block/sda3/holders"), 0o755))
	p, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sda3"}})
	require.NoError(t, err)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "/dev/sda: the root file system is on this disk")

	writeFile(t, l.fs.root, "etc/fstab", "/dev/sdb2 /data ext4 defaults 0 2\n")
	p, err = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb2"}})
	require.NoError(t, err)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is listed in /etc/fstab")
}

func TestAGroupNameThatExistsIsRefused(t *testing.T) {
	l := newLvmLab(t)
	p, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "datavg", Devices: []string{"/dev/sdb1"}})
	require.NoError(t, err)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "a volume group named datavg exists already")
	_, err = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "-bad", Devices: []string{"/dev/sdb1"}})
	require.ErrorContains(t, err, "must start with a letter or digit")
}

func TestAFailedGroupTakesAwayOnlyWhatWasMade(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1", "/dev/sdb2"}})
	l.failOn = "vgcreate"
	res, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "taken away again")
	require.True(t, res.Undone)
	require.Equal(t, "pvcreate /dev/sdb1\npvcreate /dev/sdb2\nvgcreate newvg /dev/sdb1 /dev/sdb2\npvremove --yes /dev/sdb1\npvremove --yes /dev/sdb2", l.ran(),
		"the group was never made, so it is not removed; the physical volumes made here are")
	require.Empty(t, l.pvs)
}

func TestAGroupThatSomeoneElseMadeUnderTheNameIsNeverRemoved(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1"}})
	// Someone makes newvg with a volume on other disks after the plan was read; our vgcreate then fails.
	orig := l.run
	l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "vgcreate" {
			l.mu.Lock()
			l.vgs["newvg"] = &lvmGroup{name: "newvg", size: 8 * mib, free: 4 * mib, extent: 4 * mib, attr: "wz--n-"}
			l.lvs = append(l.lvs, lvmVolume{name: "theirs", vg: "newvg", size: 4 * mib, attr: "-wi-a-----", segtype: "linear"})
			l.pvs["/dev/sdd1"] = "newvg"
			l.mu.Unlock()
			return []byte("already exists"), errors.New("exit status 5")
		}
		return orig(ctx, name, args...)
	}
	l.runLong = l.run
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.Error(t, err)
	require.NotContains(t, l.ran(), "vgremove", "a group that is not the one made here is left alone")
	require.NotNil(t, l.vgs["newvg"])
	require.NotNil(t, findVolume(l.lvs, "newvg", "theirs"))
}

func TestABootOrSystemPartitionIsNeverAPhysicalVolume(t *testing.T) {
	l := newLvmLab(t)
	for _, c := range []struct{ typ, want string }{
		{"21686148-6449-6E6F-744E-656564454649", "a BIOS boot partition"},
		{"C12A7328-F81F-11D2-BA4B-00A0C93EC93B", "an EFI system partition"},
		{"ef", "an EFI system partition"},
		{"", "partition type could not be read"},
	} {
		n := l.parts["/dev/sdb1"]
		n.PartType = c.typ
		l.parts["/dev/sdb1"] = n
		p, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1"}})
		require.NoError(t, err)
		require.Contains(t, strings.Join(p.Refusals, "\n"), c.want, c.typ)
	}
}

func TestCreateAVolumeRoundsToWholeExtentsAndMakesTheFileSystem(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "docs", SizeBytes: 10*mib + 1, Fstype: "ext4"})
	p, _ := planLvm(context.Background(), l.sysEnv, req)
	require.Equal(t, 12*mib, p.SizeBytes)
	require.False(t, p.NeedsAck)
	res, err := applyLvm(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.False(t, res.Undone)
	require.Equal(t, fmt.Sprintf("lvcreate --yes -n docs -L %db datavg\nmkfs.ext4 -q /dev/mapper/datavg-docs", 12*mib), l.ran())
}

func TestCreateAVolumeWithAllTheFreeSpace(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "all", UseAllFree: true})
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.Zero(t, l.vgs["datavg"].free)
}

func TestAVolumeThatDoesNotFitOrBreaksTheRulesIsRefused(t *testing.T) {
	l := newLvmLab(t)
	for _, c := range []struct {
		r    *pb.LvmRequest
		want string
	}{
		{&pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "big", SizeBytes: 7 * 1024 * mib}, "has only"},
		{&pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "photos", SizeBytes: 4 * mib}, "already has a logical volume named photos"},
		{&pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "x"}, "give a size"},
		{&pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "x", SizeBytes: 4 * mib, Fstype: "ntfs"}, "ext4 or xfs"},
		{&pb.LvmRequest{Action: "createlv", Vg: "nope", Lv: "x", SizeBytes: 4 * mib}, "there is no volume group nope"},
		{&pb.LvmRequest{Action: "createlv", Vg: "sysvg", Lv: "x", SizeBytes: 4 * mib}, "holds the root file system"},
		{&pb.LvmRequest{Action: "extendlv", Vg: "sysvg", Lv: "root", SizeBytes: 4 * mib}, "holds the root file system"},
	} {
		p, err := planLvm(context.Background(), l.sysEnv, c.r)
		require.NoError(t, err)
		require.Contains(t, strings.Join(p.Refusals, "\n"), c.want, c.r)
	}
	l.vgs["datavg"].attr = "wz-pn-"
	p, _ := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "x", SizeBytes: 4 * mib})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "missing a physical volume")
	require.Empty(t, l.ran())
}

func TestAVolumeThatCouldNotGetItsFileSystemIsRemoved(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "docs", SizeBytes: 8 * mib, Fstype: "xfs"})
	l.failOn = "mkfs.xfs"
	res, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "taken away again")
	require.True(t, res.Undone)
	require.Contains(t, l.ran(), "lvremove --yes datavg/docs")
	require.Nil(t, findVolume(l.lvs, "datavg", "docs"))
}

func TestAVolumeThatWasNeverMadeIsNotRemoved(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "docs", SizeBytes: 8 * mib})
	l.failOn = "lvcreate"
	res, err := applyLvm(context.Background(), l.sysEnv, req)
	require.Error(t, err)
	require.False(t, res.Undone)
	require.NotContains(t, l.ran(), "lvremove")
}

func TestExtendAVolumeAndItsFileSystem(t *testing.T) {
	l := newLvmLab(t)
	l.fstype["/dev/mapper/datavg-photos"] = "ext4"
	req := l.confirmed(t, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 1024 * mib, GrowFs: true})
	p, _ := planLvm(context.Background(), l.sysEnv, req)
	require.Empty(t, p.Refusals)
	require.True(t, p.NeedsAck)
	require.Contains(t, strings.Join(p.Warnings, "\n"), "cannot be undone")
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("lvextend -r -L +%db datavg/photos", 1024*mib), l.ran())
	require.Equal(t, 5*1024*mib, findVolume(l.lvs, "datavg", "photos").size)
}

func TestExtendWithoutGrowingTheFileSystemSaysTheFileSystemStaysTheSame(t *testing.T) {
	l := newLvmLab(t)
	l.fstype["/dev/mapper/datavg-photos"] = "ext4"
	p, _ := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 8 * mib})
	require.Contains(t, strings.Join(p.Warnings, "\n"), "keeps its size")
	require.Equal(t, fmt.Sprintf("lvextend -L +%db datavg/photos", 8*mib), p.Steps[0])
}

func TestExtendRefusesVolumesAndFileSystemsItCannotGrow(t *testing.T) {
	l := newLvmLab(t)
	p, _ := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "snap", SizeBytes: 4 * mib})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "not a plain linear volume")
	l.fstype["/dev/mapper/datavg-photos"] = "xfs"
	p, _ = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 4 * mib, GrowFs: true})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "xfs file system is grown only while it is mounted")
	l.fstype["/dev/mapper/datavg-photos"] = "ntfs"
	p, _ = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 4 * mib, GrowFs: true})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "ntfs file system is not grown")
	delete(l.fstype, "/dev/mapper/datavg-photos")
	p, _ = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 4 * mib, GrowFs: true})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "no file system was found")
	p, _ = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 100 * 1024 * mib})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "has only")
}

func TestAnExtendThatFailsAfterTheVolumeGrewSaysItStaysLarger(t *testing.T) {
	l := newLvmLab(t)
	l.fstype["/dev/mapper/datavg-photos"] = "ext4"
	req := l.confirmed(t, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 8 * mib, GrowFs: true})
	// lvextend makes the volume larger and then reports a failure (the file system could not be grown).
	orig := l.run
	l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lvextend" {
			_, _ = orig(ctx, name, args...)
			return []byte("resize2fs failed"), errors.New("exit status 5")
		}
		return orig(ctx, name, args...)
	}
	l.runLong = l.run
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "It stays larger")
	require.NotContains(t, l.ran(), "lvreduce")
}

func TestAnExtendThatDoesNotReachTheSizeIsReported(t *testing.T) {
	l := newLvmLab(t)
	l.extra["photos"] = 4 * mib
	req := l.confirmed(t, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 8 * mib})
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "expected")
}

func TestAnLvmChangeIsRefusedWhileAnotherDiskChangeRuns(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "docs", SizeBytes: 8 * mib})
	release, busy := diskWorkStart("a format of /dev/sdz")
	require.Empty(t, busy)
	defer release()
	_, err := applyLvm(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "is running right now")
	require.Empty(t, l.ran())
}

func TestTheToolsHaveToBeInstalled(t *testing.T) {
	l := newLvmLab(t)
	l.has = func(b string) bool { return b != "lvextend" }
	_, err := planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "extendlv", Vg: "datavg", Lv: "photos", SizeBytes: 4 * mib})
	require.ErrorContains(t, err, "lvextend is not installed")
	_, err = planLvm(context.Background(), l.sysEnv, &pb.LvmRequest{Action: "removevg", Vg: "datavg"})
	require.ErrorContains(t, err, "the action must be")
}

func TestTheCleanUpOfAFailedGroupStillRunsWhenTheTimeForTheChangeRanOut(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createvg", Vg: "newvg", Devices: []string{"/dev/sdb1", "/dev/sdb2"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := l.run
	l.run = func(c context.Context, name string, args ...string) ([]byte, error) {
		if err := c.Err(); err != nil {
			return nil, err // a command given a context that has run out does not run
		}
		if name == "vgcreate" {
			cancel()
			return nil, errors.New("signal: killed")
		}
		return orig(c, name, args...)
	}
	l.runLong = l.run
	res, err := applyLvm(ctx, l.sysEnv, req)
	require.Error(t, err)
	require.True(t, res.Undone, "%v", res.Steps)
	require.Empty(t, l.pvs)
}

func TestTheCleanUpOfAFailedVolumeStillRunsWhenTheTimeForTheChangeRanOut(t *testing.T) {
	l := newLvmLab(t)
	req := l.confirmed(t, &pb.LvmRequest{Action: "createlv", Vg: "datavg", Lv: "data", SizeBytes: 4 * mib})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := l.run
	l.run = func(c context.Context, name string, args ...string) ([]byte, error) {
		if err := c.Err(); err != nil {
			return nil, err
		}
		out, err := orig(c, name, args...)
		if name == "lvcreate" {
			cancel() // the volume was made, then the time ran out
			return out, errors.New("signal: killed")
		}
		return out, err
	}
	l.runLong = l.run
	res, err := applyLvm(ctx, l.sysEnv, req)
	require.Error(t, err)
	require.True(t, res.Undone, "%v", res.Steps)
	require.Contains(t, l.ran(), "lvremove --yes datavg/data")
}
