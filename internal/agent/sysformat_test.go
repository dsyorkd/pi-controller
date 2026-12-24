package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// fmtLab is a node with one data disk, sdb, and a recorded list of commands. The disk is described by what
// lsblk would print; a test changes disk to change what the node says.
type fmtLab struct {
	sysEnv
	mu      sync.Mutex
	disk    fmtNode
	cmds    []string
	lsblks  int
	onLsblk func(n int, d *fmtNode) // changes the disk before the nth lsblk answer
	failOn  string                  // a command prefix that fails
	blkid   map[string]string       // what blkid -p says about a device, where lsblk (without udev) said nothing
	fuser   map[string]string       // what fuser prints for a device that something has open
	fuserFn func(dev string) ([]byte, error)
	twins   []fmtNode // other disks the node has, as the list of all disks shows them
}

// holdersDir makes the folder sysfs has for a block device, empty: nothing is built on it.
func (l *fmtLab) holdersDir(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block", n, "holders"), 0o755))
	}
}

func dataDisk() fmtNode {
	return fmtNode{Name: "sdb", Path: "/dev/sdb", Type: "disk", Size: 1000204886016, Model: "WD Blue", Serial: "WD-1234", Tran: "sata",
		Children: []fmtNode{
			{Name: "sdb1", Path: "/dev/sdb1", Type: "part", Size: 500000000000, Fstype: "ext4", Label: "photos", UUID: "uuid-1", PartUUID: "pu-1"},
			{Name: "sdb2", Path: "/dev/sdb2", Type: "part", Size: 500000000000, Fstype: "ntfs", Label: "backup", UUID: "uuid-2", PartUUID: "pu-2"},
		}}
}

func newFmtLab(t *testing.T) *fmtLab {
	t.Helper()
	l := &fmtLab{disk: dataDisk()}
	l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "wipefs", "mkfs.ext4", "mkfs.xfs", "partprobe", "udevadm", "fuser"}, nil)
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n")
	writeFile(t, l.fs.root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")
	writeFile(t, l.fs.root, "etc/fstab", "# nothing\nUUID=root / ext4 defaults 0 1\n")
	l.holdersDir(t, "sdb", "sdb1", "sdb2")
	l.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		l.cmds = append(l.cmds, key)
		if l.failOn != "" && strings.HasPrefix(key, l.failOn) {
			return []byte("mkfs.ext4: boom"), errors.New("exit status 1")
		}
		if name == "fuser" {
			if l.fuserFn != nil {
				return l.fuserFn(args[len(args)-1])
			}
			if out, ok := l.fuser[args[len(args)-1]]; ok {
				return []byte(out), nil
			}
			return nil, errors.New("exit status 1") // nothing has it open
		}
		if name == "lsblk" && strings.Contains(key, "--nodeps") {
			b, _ := json.Marshal(map[string]any{"blockdevices": append([]fmtNode{l.disk}, l.twins...)})
			return b, nil
		}
		if name == "lsblk" {
			l.lsblks++
			if l.onLsblk != nil {
				l.onLsblk(l.lsblks, &l.disk)
			}
			b, _ := json.Marshal(map[string]any{"blockdevices": []fmtNode{l.disk}})
			return b, nil
		}
		if name == "blkid" {
			if out, ok := l.blkid[args[len(args)-1]]; ok {
				return []byte(out), nil
			}
			return nil, errors.New("exit status 2") // lsblk already said everything in these tests
		}
		if strings.HasPrefix(name, "mkfs.") {
			// The disk now holds the new filesystem and nothing else.
			l.disk.Children = nil
			l.disk.Fstype = strings.TrimPrefix(name, "mkfs.")
			for i, a := range args {
				if a == "-L" {
					l.disk.Label = args[i+1]
				}
			}
			l.disk.UUID = "new-uuid"
		}
		return nil, nil
	}
	t.Cleanup(func() { formatMu.Lock(); formatting = ""; formatMu.Unlock() })
	return l
}

func (l *fmtLab) ran() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.cmds, "\n")
}

func (l *fmtLab) req(mut ...func(*pb.FormatRequest)) *pb.FormatRequest {
	r := &pb.FormatRequest{Device: "/dev/sdb", Fstype: "ext4", Label: "data"}
	for _, m := range mut {
		m(r)
	}
	return r
}

// confirmed is a request that carries everything a person who read the plan would send.
func (l *fmtLab) confirmed(t *testing.T, mut ...func(*pb.FormatRequest)) *pb.FormatRequest {
	t.Helper()
	p, err := planFormat(context.Background(), l.sysEnv, l.req(mut...))
	require.NoError(t, err)
	r := l.req(mut...)
	r.ConfirmName, r.Serial, r.PlanDigest = p.Name, p.Serial, p.Digest
	return r
}

func TestAPlanNamesTheDiskAndEverythingThatWouldBeDestroyed(t *testing.T) {
	l := newFmtLab(t)
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
	assert.Equal(t, "sdb", p.Name)
	assert.Equal(t, "WD Blue", p.Model)
	assert.Equal(t, "WD-1234", p.Serial)
	assert.Equal(t, int64(1000204886016), p.SizeBytes)
	require.Len(t, p.Contents, 2)
	assert.Contains(t, p.Contents[0], `sdb1, ext4 "photos"`)
	assert.Contains(t, p.Contents[1], `sdb2, ntfs "backup"`)
	assert.ElementsMatch(t, []string{"ext4", "xfs"}, p.AvailableFstypes)
	assert.NotEmpty(t, p.Digest)
	assert.NotContains(t, l.ran(), "wipefs", "a plan writes nothing")
}

func TestADiskThatSomethingUsesIsRefusedAndNothingIsWritten(t *testing.T) {
	cases := map[string]struct {
		setup func(l *fmtLab, t *testing.T)
		want  string
	}{
		"a mounted partition": {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].Mountpoint = "/mnt/photos" }, "sdb1 is in use at /mnt/photos"},
		"mounted per the kernel": {func(l *fmtLab, t *testing.T) {
			writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n/dev/sdb2 /srv/x ext4 rw 0 0\n")
		}, "sdb2 is mounted at /srv/x"},
		"swap per lsblk": {func(l *fmtLab, _ *testing.T) { l.disk.Children[1].Mountpoint = "[SWAP]" }, "sdb2 is used as swap"},
		"swap per the kernel": {func(l *fmtLab, t *testing.T) {
			writeFile(t, l.fs.root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n/dev/sdb2 partition 1000 0 -2\n")
		}, "sdb2 is used as swap"},
		"the system folder":   {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].Mountpoint = "/boot/firmware" }, "holds system or boot files"},
		"the root":            {func(l *fmtLab, _ *testing.T) { l.disk.Children[1].Mountpoint = "/" }, "holds system or boot files"},
		"an EFI partition":    {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].PartType = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B" }, "an EFI system partition"},
		"a Pi boot partition": {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].Label = "bootfs" }, "how a boot or system partition is named"},
		"LVM":                 {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].Fstype = "LVM2_member" }, "an LVM volume group"},
		"an LVM volume": {func(l *fmtLab, _ *testing.T) {
			l.disk.Children[0].Children = []fmtNode{{Name: "vg-root", Path: "/dev/mapper/vg-root", Type: "lvm"}}
		}, "lvm volume built on this disk"},
		"RAID": {func(l *fmtLab, _ *testing.T) { l.disk.Children[1].Fstype = "linux_raid_member" }, "a RAID array"},
		"a RAID volume": {func(l *fmtLab, _ *testing.T) {
			l.disk.Children[1].Children = []fmtNode{{Name: "md0", Path: "/dev/md0", Type: "raid1"}}
		}, "part of a RAID array"},
		"ZFS":                 {func(l *fmtLab, _ *testing.T) { l.disk.Children[1].Fstype = "zfs_member" }, "a ZFS pool"},
		"an encrypted volume": {func(l *fmtLab, _ *testing.T) { l.disk.Children[1].Fstype = "crypto_LUKS" }, "an encrypted volume"},
		"holders":             {func(l *fmtLab, t *testing.T) { writeFile(t, l.fs.root, "sys/class/block/sdb1/holders/dm-3/x", "") }, "sdb1 is in use by dm-3"},
		"fstab by UUID": {func(l *fmtLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/fstab", "UUID=uuid-2 /srv/backup ntfs defaults 0 0\n")
		}, "sdb2 is listed in /etc/fstab (/srv/backup)"},
		"fstab by path": {func(l *fmtLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/fstab", "/dev/sdb1 /srv/p ext4 defaults 0 0\n")
		}, "sdb1 is listed in /etc/fstab"},
		"fstab by label": {func(l *fmtLab, t *testing.T) {
			writeFile(t, l.fs.root, "etc/fstab", "LABEL=photos /srv/p ext4 defaults 0 0\n")
		}, "sdb1 is listed in /etc/fstab"},
		"K3s data": {func(l *fmtLab, _ *testing.T) { l.disk.Children[0].Mountpoint = "/var/lib/rancher" }, "K3s keeps its data"},
		"an NFS export": {func(l *fmtLab, t *testing.T) {
			l.disk.Children[0].Mountpoint = "/srv/share"
			writeFile(t, l.fs.root, "etc/exports", "/srv/share 10.0.0.0/24(rw)\n")
		}, "shared over NFS"},
		"iSCSI by transport": {func(l *fmtLab, _ *testing.T) { l.disk.Tran = "iscsi" }, "attached over the network (iscsi)"},
		"iSCSI by path": {func(l *fmtLab, t *testing.T) {
			require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "dev/disk/by-path"), 0o755))
			require.NoError(t, os.Symlink("../../sdb", filepath.Join(l.fs.root, "dev/disk/by-path/ip-10.0.0.9:3260-iscsi-iqn.x-lun-0")))
		}, "iSCSI disk"},
		"an NBD disk":         {func(l *fmtLab, _ *testing.T) { l.disk.Name, l.disk.Path = "nbd0", "/dev/nbd0" }, "network block device"},
		"a partition":         {func(l *fmtLab, _ *testing.T) { l.disk.Type = "part" }, "not a whole disk"},
		"a loop device":       {func(l *fmtLab, _ *testing.T) { l.disk.Type = "loop" }, "not a whole disk"},
		"a read-only disk":    {func(l *fmtLab, _ *testing.T) { l.disk.RO = true }, "read-only"},
		"no size":             {func(l *fmtLab, _ *testing.T) { l.disk.Size = 0 }, "reports no size"},
		"a restart is coming": {func(l *fmtLab, _ *testing.T) { restartPending = func() string { return "reboot" } }, "about to start"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := newFmtLab(t)
			old := restartPending
			t.Cleanup(func() { restartPending = old })
			tc.setup(l, t)
			p, err := planFormat(context.Background(), l.sysEnv, l.req())
			require.NoError(t, err)
			assert.Contains(t, strings.Join(p.Refusals, "\n"), tc.want)
			r := l.req(func(r *pb.FormatRequest) { r.ConfirmName, r.Serial, r.PlanDigest = p.Name, p.Serial, p.Digest })
			_, err = applyFormat(context.Background(), l.sysEnv, r)
			require.Error(t, err)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), err.Error())
			assert.NotContains(t, l.ran(), "wipefs")
			assert.NotContains(t, l.ran(), "mkfs.")
		})
	}
}

func TestEveryReasonIsListedNotJustTheFirst(t *testing.T) {
	l := newFmtLab(t)
	l.disk.Children[0].Mountpoint = "/boot/firmware"
	l.disk.Children[1].Fstype = "zfs_member"
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(p.Refusals), 2)
}

func TestTheRequestMustRepeatTheNameTheSerialAndThePlan(t *testing.T) {
	for name, mut := range map[string]func(r *pb.FormatRequest){
		"no name":      func(r *pb.FormatRequest) { r.ConfirmName = "" },
		"wrong name":   func(r *pb.FormatRequest) { r.ConfirmName = "sdc" },
		"the path":     func(r *pb.FormatRequest) { r.ConfirmName = "/dev/sdb" },
		"wrong case":   func(r *pb.FormatRequest) { r.ConfirmName = "SDB" },
		"wrong serial": func(r *pb.FormatRequest) { r.Serial = "WD-9999" },
		"no serial":    func(r *pb.FormatRequest) { r.Serial = "" },
		"no digest":    func(r *pb.FormatRequest) { r.PlanDigest = "" },
		"another plan": func(r *pb.FormatRequest) { r.PlanDigest = strings.Repeat("0", 64) },
		"other fs":     func(r *pb.FormatRequest) { r.Fstype = "xfs" }, // the plan read was for ext4
	} {
		t.Run(name, func(t *testing.T) {
			l := newFmtLab(t)
			r := l.confirmed(t)
			mut(r)
			_, err := applyFormat(context.Background(), l.sysEnv, r)
			require.Error(t, err)
			assert.NotContains(t, l.ran(), "wipefs")
			assert.NotContains(t, l.ran(), "mkfs.")
		})
	}
}

func TestADiskThatChangedSinceThePlanWasReadIsNotErased(t *testing.T) {
	l := newFmtLab(t)
	r := l.confirmed(t)
	// Something is mounted from the disk after the plan was read.
	l.disk.Children[0].Mountpoint = "/mnt/new"
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.NotContains(t, l.ran(), "wipefs")
}

func TestTheSerialIsReadAgainRightBeforeTheErase(t *testing.T) {
	l := newFmtLab(t)
	r := l.confirmed(t)
	before := l.lsblks
	// The disk answers as it was for the checks at the start, then another disk has taken the name.
	l.onLsblk = func(n int, d *fmtNode) {
		if n > before+1 {
			d.Serial = "SEAGATE-77"
		}
	}
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed just before")
	assert.NotContains(t, l.ran(), "wipefs")
	assert.NotContains(t, l.ran(), "mkfs.")
}

func TestAFormatWipesThePartitionsThenTheDiskThenMakesTheFilesystem(t *testing.T) {
	l := newFmtLab(t)
	res, err := applyFormat(context.Background(), l.sysEnv, l.confirmed(t))
	require.NoError(t, err)
	assert.Equal(t, "new-uuid", res.Uuid)
	ran := l.ran()
	i1 := strings.Index(ran, "wipefs --all /dev/sdb1")
	i2 := strings.Index(ran, "wipefs --all /dev/sdb2")
	i3 := strings.Index(ran, "wipefs --all /dev/sdb\n")
	i4 := strings.Index(ran, "mkfs.ext4 -L data /dev/sdb")
	require.True(t, i1 >= 0 && i2 > i1 && i3 > i2 && i4 > i3, ran)
	for _, force := range []string{" -f ", " -F", "--force"} {
		assert.NotContains(t, ran, force, "no command is told to ignore what it finds")
	}
	for _, c := range l.cmds {
		for _, a := range strings.Fields(c) {
			if strings.HasPrefix(a, "/dev/") {
				assert.Regexp(t, `^/dev/sdb[12]?$`, a, "only the disk that was shown is touched")
			}
		}
	}
	// One at a time: the marker is gone again.
	formatMu.Lock()
	assert.Empty(t, formatting)
	formatMu.Unlock()
}

func TestADiskWithoutASerialNumberSaysSoAndMustBeConfirmedWithNone(t *testing.T) {
	l := newFmtLab(t)
	l.disk.Serial = ""
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, p.IdentityNote, "no serial number")
	r := l.confirmed(t)
	assert.Empty(t, r.Serial)
	_, err = applyFormat(context.Background(), l.sysEnv, r)
	require.NoError(t, err)

	l = newFmtLab(t)
	l.disk.Serial = ""
	r = l.confirmed(t)
	r.Serial = "WD-1234" // a serial the disk does not have
	_, err = applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
}

func TestAFailedCommandStopsTheFormatAndSaysWhatHadRun(t *testing.T) {
	l := newFmtLab(t)
	l.failOn = "mkfs.ext4"
	res, err := applyFormat(context.Background(), l.sysEnv, l.confirmed(t))
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, err.Error(), "half erased")
	assert.Contains(t, err.Error(), "wipefs --all /dev/sdb")
	assert.NotNil(t, res)
	formatMu.Lock()
	assert.Empty(t, formatting, "the next request is not blocked")
	formatMu.Unlock()
}

func TestOnlyOneDiskIsFormattedAtATime(t *testing.T) {
	l := newFmtLab(t)
	r := l.confirmed(t)
	formatMu.Lock()
	formatting = "/dev/sdc"
	formatMu.Unlock()
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "another disk is being formatted")
	_, err = applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.NotContains(t, l.ran(), "wipefs")
}

func TestBadInputNeverReachesTheDisk(t *testing.T) {
	for name, req := range map[string]*pb.FormatRequest{
		"a relative path": {Device: "sdb", Fstype: "ext4"},
		"traversal":       {Device: "/dev/../etc/passwd", Fstype: "ext4"},
		"outside /dev":    {Device: "/etc/passwd", Fstype: "ext4"},
		"a space":         {Device: "/dev/sdb 1", Fstype: "ext4"},
		"an option":       {Device: "/dev/sdb", Fstype: "ext4 -F"},
		"ntfs":            {Device: "/dev/sdb", Fstype: "ntfs"},
		"a long label":    {Device: "/dev/sdb", Fstype: "ext4", Label: "this-is-far-too-long"},
		"a label option":  {Device: "/dev/sdb", Fstype: "ext4", Label: "-F"},
		"label spaces":    {Device: "/dev/sdb", Fstype: "ext4", Label: "my disk"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newFmtLab(t)
			_, err := planFormat(context.Background(), l.sysEnv, req)
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.NotContains(t, l.ran(), "lsblk")
		})
	}
}

func TestAMissingFilesystemToolOrWipefsIsRefused(t *testing.T) {
	l := newFmtLab(t)
	p, err := planFormat(context.Background(), l.sysEnv, l.req(func(r *pb.FormatRequest) { r.Fstype = "btrfs" }))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "mkfs.btrfs is not installed")

	l.has = func(b string) bool { return b == "lsblk" || b == "blkid" || b == "mkfs.ext4" }
	p, err = planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "wipefs is not installed")
}

func TestALoopDeviceIsFormattedOnlyWhenATestAllowsIt(t *testing.T) {
	l := newFmtLab(t)
	l.disk = fmtNode{Name: "loop9", Path: "/dev/loop9", Type: "loop", Size: 64 << 20}
	l.holdersDir(t, "loop9")
	req := func(r *pb.FormatRequest) { r.Device = "/dev/loop9" }
	p, err := planFormat(context.Background(), l.sysEnv, l.req(req))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refusals)
	formatAllowLoop = true
	defer func() { formatAllowLoop = false }()
	p, err = planFormat(context.Background(), l.sysEnv, l.req(req))
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
}

func TestWhatLsblkDoesNotSayWithoutUdevIsReadFromTheDisk(t *testing.T) {
	l := newFmtLab(t)
	// No udev database: lsblk shows bare partitions. blkid reads the signatures themselves.
	l.disk.Children = []fmtNode{{Name: "sdb1", Path: "/dev/sdb1", Type: "part", Size: 500000000000}, {Name: "sdb2", Path: "/dev/sdb2", Type: "part", Size: 400000000000}}
	l.blkid = map[string]string{
		"/dev/sdb":  "PTTYPE=gpt\n",
		"/dev/sdb1": "TYPE=vfat\nLABEL=SYSTEM\nUUID=AAAA-BBBB\nPART_ENTRY_TYPE=c12a7328-f81f-11d2-ba4b-00a0c93ec93b\n",
		"/dev/sdb2": "TYPE=ext4\nLABEL=photos\nUUID=u2\n",
	}
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "an EFI system partition")
	assert.Contains(t, p.Contents[0], "gpt partition table")
	assert.Contains(t, strings.Join(p.Contents, "\n"), `sdb2, ext4 "photos"`)

	l.has = func(b string) bool { return b != "blkid" }
	p, err = planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "blkid is not installed")
}

// The disk must be read completely: whatever cannot be read is a reason to refuse, never a reason to go on.
func TestAnythingTheAgentCannotReadIsARefusalNotAPass(t *testing.T) {
	cases := map[string]struct {
		setup func(l *fmtLab, t *testing.T)
		want  string
	}{
		"no mounts file": {func(l *fmtLab, t *testing.T) {
			require.NoError(t, os.Remove(filepath.Join(l.fs.root, "proc/self/mounts")))
		}, "could not read /proc/self/mounts"},
		"mounts is a folder": {func(l *fmtLab, t *testing.T) {
			p := filepath.Join(l.fs.root, "proc/self/mounts")
			require.NoError(t, os.Remove(p))
			require.NoError(t, os.Mkdir(p, 0o755))
		}, "could not read /proc/self/mounts"},
		"no swaps file": {func(l *fmtLab, t *testing.T) {
			require.NoError(t, os.Remove(filepath.Join(l.fs.root, "proc/swaps")))
		}, "could not read /proc/swaps"},
		"fstab that cannot be read": {func(l *fmtLab, t *testing.T) {
			p := filepath.Join(l.fs.root, "etc/fstab")
			require.NoError(t, os.Remove(p))
			require.NoError(t, os.Mkdir(p, 0o755)) // a file that exists but cannot be read as one
		}, "could not read /etc/fstab"},
		"fstab.d file that cannot be read": {func(l *fmtLab, t *testing.T) {
			require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "etc/fstab.d/extra"), 0o755))
		}, "could not read /etc/fstab.d/extra"},
		"holders that cannot be read": {func(l *fmtLab, t *testing.T) {
			require.NoError(t, os.RemoveAll(filepath.Join(l.fs.root, "sys/class/block/sdb1")))
		}, "could not read what holds sdb1"},
		"blkid that fails": {func(l *fmtLab, t *testing.T) {
			l.blkid = map[string]string{}
			orig := l.run
			l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "blkid" && args[len(args)-1] == "/dev/sdb2" {
					return nil, errors.New("exit status 4")
				}
				return orig(ctx, name, args...)
			}
		}, "blkid could not read /dev/sdb2"},
		"fuser missing": {func(l *fmtLab, t *testing.T) {
			l.has = func(b string) bool { return b != "fuser" }
		}, "fuser (the psmisc package) is not installed"},
		"fuser fails": {func(l *fmtLab, t *testing.T) {
			l.fuserFn = func(string) ([]byte, error) { return nil, errors.New("exit status 126") }
		}, "fuser failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := newFmtLab(t)
			tc.setup(l, t)
			p, err := planFormat(context.Background(), l.sysEnv, l.req())
			require.NoError(t, err)
			assert.Contains(t, strings.Join(p.Refusals, "\n"), tc.want)
			r := l.req(func(r *pb.FormatRequest) { r.ConfirmName, r.Serial, r.PlanDigest = p.Name, p.Serial, p.Digest })
			_, err = applyFormat(context.Background(), l.sysEnv, r)
			require.Error(t, err)
			assert.NotContains(t, l.ran(), "wipefs")
			assert.NotContains(t, l.ran(), "mkfs.")
		})
	}
}

func TestMissingFilesAreNormalWhereTheySayNothingIsThere(t *testing.T) {
	l := newFmtLab(t)
	require.NoError(t, os.Remove(filepath.Join(l.fs.root, "etc/fstab"))) // no fstab at all
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
	// blkid saying "nothing found" (exit 2) is not a failure either; the lab answers that for every device.
}

func TestAProgramThatHasTheDiskOpenWithoutMountingItIsFound(t *testing.T) {
	for name, dev := range map[string]string{"the disk": "/dev/sdb", "a partition": "/dev/sdb2"} {
		t.Run(name, func(t *testing.T) {
			l := newFmtLab(t)
			writeFile(t, l.fs.root, "proc/4242/comm", "qemu-system-x86\n")
			l.fuser = map[string]string{dev: " 4242c"}
			p, err := planFormat(context.Background(), l.sysEnv, l.req())
			require.NoError(t, err)
			assert.Contains(t, strings.Join(p.Refusals, "\n"), "qemu-system-x86 (pid 4242)")
			_, err = applyFormat(context.Background(), l.sysEnv, l.req(func(r *pb.FormatRequest) { r.ConfirmName, r.Serial, r.PlanDigest = p.Name, p.Serial, p.Digest }))
			require.Error(t, err)
			assert.NotContains(t, l.ran(), "wipefs")
		})
	}
}

func TestAProgramThatOpensTheDiskJustBeforeTheEraseStopsIt(t *testing.T) {
	l := newFmtLab(t)
	r := l.confirmed(t)
	asked := 0
	l.fuserFn = func(dev string) ([]byte, error) {
		asked++
		if asked > 3 { // after the first plan's three checks (disk and two partitions)
			return []byte(" 99"), nil
		}
		return nil, errors.New("exit status 1")
	}
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.NotContains(t, l.ran(), "wipefs")
}

func TestTwoDisksThatLookTheSameButAreNotTheSameGiveDifferentPlans(t *testing.T) {
	plan := func(mut func(d *fmtNode), blkid map[string]string) *pb.FormatPlan {
		l := newFmtLab(t)
		l.disk.Serial = "" // an adapter that reports the same (empty) serial for every disk
		l.disk.Wwn = ""
		mut(&l.disk)
		l.blkid = blkid
		p, err := planFormat(context.Background(), l.sysEnv, l.req())
		require.NoError(t, err)
		return p
	}
	same := func(*fmtNode) {}
	a := plan(same, map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=aaaa\n"})
	b := plan(same, map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=bbbb\n"})
	c := plan(func(d *fmtNode) { d.Children[1].UUID = "uuid-other" }, map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=aaaa\n"})
	d := plan(func(d *fmtNode) { d.Children[0].PartUUID = "pu-other" }, map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=aaaa\n"})
	assert.NotEqual(t, a.Digest, b.Digest, "another partition table id")
	assert.NotEqual(t, a.Digest, c.Digest, "another filesystem id")
	assert.NotEqual(t, a.Digest, d.Digest, "another partition id")
	assert.Contains(t, strings.Join(a.Ids, "\n"), "partition table id aaaa")
	assert.Contains(t, strings.Join(a.Ids, "\n"), "sdb1 filesystem id uuid-1")
	assert.Contains(t, strings.Join(a.Ids, "\n"), "sdb1 partition id pu-1")
}

func TestAReplugTwinWithTheSameLayoutIsRefused(t *testing.T) {
	l := newFmtLab(t)
	l.disk.Serial = ""
	l.blkid = map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=aaaa\n"}
	r := l.confirmed(t)
	// /dev/sdb is now a look-alike: same size, model, labels, but other ids.
	l.blkid = map[string]string{"/dev/sdb": "PTTYPE=gpt\nPTUUID=bbbb\n"}
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.NotContains(t, l.ran(), "wipefs")
}

func TestTheWorldWideNameMustMatchAsWellAsTheSerial(t *testing.T) {
	l := newFmtLab(t)
	l.disk.Wwn = "0x5000c500aaaa"
	r := l.confirmed(t)
	r.Wwn = "0x5000c500bbbb"
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "world-wide name")
	assert.NotContains(t, l.ran(), "wipefs")
	r.Wwn = ""
	_, err = applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err, "an empty name does not match a disk that has one")
	assert.NotContains(t, l.ran(), "wipefs")
}

func TestTwoEmptySerialsDoNotMakeTwoDisksTheSame(t *testing.T) {
	l := newFmtLab(t)
	l.disk = fmtNode{Name: "sdb", Path: "/dev/sdb", Type: "disk", Size: 8 << 30, Model: "Generic Flash"}
	l.twins = []fmtNode{{Name: "sdc", Path: "/dev/sdc", Type: "disk", Size: 8 << 30, Model: "Generic Flash"}}
	p, err := planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "/dev/sdc looks exactly the same")
	// Alone, the same disk is fine.
	l.twins = nil
	p, err = planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
	// A twin of another size or model is not a look-alike.
	l.twins = []fmtNode{{Name: "sdc", Path: "/dev/sdc", Type: "disk", Size: 16 << 30, Model: "Generic Flash"}}
	p, err = planFormat(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
}

func TestTheListOfDisksIsReadAgainRightBeforeTheWipe(t *testing.T) {
	l := newFmtLab(t)
	r := l.confirmed(t)
	before := l.lsblks
	// The planned disk is there for the two plan reads; the third read (the one the wipe works from) shows a
	// different disk with the same name and serial: another partition table and another filesystem.
	l.onLsblk = func(n int, d *fmtNode) {
		if n > before+1 {
			d.Children[0].UUID = "uuid-swapped"
		}
	}
	_, err := applyFormat(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed just before")
	assert.NotContains(t, l.ran(), "wipefs")
	assert.NotContains(t, l.ran(), "mkfs.")
}
