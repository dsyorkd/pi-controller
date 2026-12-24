package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const mountLsblk = `{"blockdevices":[
 {"name":"mmcblk0","path":"/dev/mmcblk0","type":"disk","size":31914983424,"children":[
   {"name":"mmcblk0p1","path":"/dev/mmcblk0p1","type":"part","size":536870912,"fstype":"vfat","mountpoint":"/boot/firmware"},
   {"name":"mmcblk0p2","path":"/dev/mmcblk0p2","type":"part","size":31375,"fstype":"ext4","mountpoint":"/"}]},
 {"name":"sda","path":"/dev/sda","type":"disk","size":500107862016,"children":[
   {"name":"sda1","path":"/dev/sda1","type":"part","size":400000000000,"fstype":"ext4"},
   {"name":"sda2","path":"/dev/sda2","type":"part","size":1000000000,"fstype":"swap"},
   {"name":"sda3","path":"/dev/sda3","type":"part","size":1000000000,"fstype":"crypto_LUKS"},
   {"name":"sda4","path":"/dev/sda4","type":"part","size":1000000000}]},
 {"name":"sdb","path":"/dev/sdb","type":"disk","size":1000000000000,"fstype":"ext4"},
 {"name":"sdc","path":"/dev/sdc","type":"disk","size":1000000000000,"children":[
   {"name":"sdc1","path":"/dev/sdc1","type":"part","size":1000000000000,"fstype":"ext4","mountpoint":"/mnt/old"}]}]}`

const baseProcMounts = `/dev/mmcblk0p2 / ext4 rw,noatime 0 0
/dev/mmcblk0p1 /boot/firmware vfat rw 0 0
/dev/sdc1 /mnt/old ext4 rw,nosuid,nodev 0 0
/dev/sdc1 /mnt/old/inner ext4 rw 0 0
/dev/sdd1 /var/lib/pi-agent ext4 rw 0 0
nas:/export /mnt/nas nfs4 rw,vers=4.2 0 0
`

// mountEnv is a node whose mount, umount and mkdir change a fake /proc/self/mounts and folders.
type mountEnv struct {
	*changeEnv
	failMount bool
}

func newMountEnv(t *testing.T, proc string) *mountEnv {
	me := &mountEnv{changeEnv: newChangeEnv(t, "lsblk", "blkid", "findmnt")}
	writeFile(t, me.fs.root, "proc/self/mounts", proc)
	writeFile(t, me.fs.root, "etc/fstab", "# /etc/fstab\nUUID=aaaa-1 / ext4 defaults 0 1\n")
	inner := me.run
	me.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		_, _ = inner(ctx, name, args...) // records the command
		me.mu.Lock()
		defer me.mu.Unlock()
		switch {
		case name == "lsblk":
			return []byte(mountLsblk), nil
		case name == "blkid" && len(args) == 5 && args[1] == "UUID":
			return []byte("1111-2222\n"), nil
		case name == "blkid" && len(args) == 5 && args[1] == "TYPE":
			return []byte("ext4\n"), nil
		case name == "findmnt":
			b, _ := os.ReadFile(args[2])
			if strings.Contains(string(b), "BAD") {
				return []byte("1 parse error, 0 errors, 0 warnings\n"), errors.New("exit 1")
			}
			return []byte("Success, no errors or warnings.\n"), nil
		case name == "mkdir":
			_ = os.MkdirAll(filepath.Join(me.fs.root, args[1]), 0o755)
		case name == "rmdir":
			_ = os.Remove(filepath.Join(me.fs.root, args[0]))
		case name == mountCmd:
			if me.failMount {
				return []byte("mount: wrong fs type"), errors.New("exit 32")
			}
			src, target := args[len(args)-2], args[len(args)-1]
			me.appendMount(src + " " + target + " ext4 rw,nosuid,nodev 0 0\n")
		case name == umountCmd:
			me.dropMount(args[0])
		default:
			_ = key
		}
		return nil, nil
	}
	return me
}

func (me *mountEnv) appendMount(line string) {
	p := filepath.Join(me.fs.root, "proc/self/mounts")
	b, _ := os.ReadFile(p)
	_ = os.WriteFile(p, append(b, line...), 0o644)
}

func (me *mountEnv) dropMount(target string) {
	p := filepath.Join(me.fs.root, "proc/self/mounts")
	b, _ := os.ReadFile(p)
	var keep []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == target {
			continue
		}
		keep = append(keep, l)
	}
	_ = os.WriteFile(p, []byte(strings.Join(keep, "\n")+"\n"), 0o644)
}

func (me *mountEnv) fstab() string {
	b, _ := os.ReadFile(filepath.Join(me.fs.root, "etc/fstab"))
	return string(b)
}

func (me *mountEnv) mounts() string {
	b, _ := os.ReadFile(filepath.Join(me.fs.root, "proc/self/mounts"))
	return string(b)
}

func mountReq(dev, mp string, persist, ro bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "mount", StorageAction: "mount", Device: dev, Mountpoint: mp, Persist: persist, ReadOnly: ro}
}

func unmountReq(mp string, persist bool) *pb.SystemChange {
	return &pb.SystemChange{Kind: "mount", StorageAction: "unmount", Mountpoint: mp, Persist: persist}
}

func TestMountPlanRefusals(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	require.NoError(t, os.MkdirAll(filepath.Join(me.fs.root, "mnt/full"), 0o755))
	writeFile(t, me.fs.root, "mnt/full/file", "x")
	writeFile(t, me.fs.root, "mnt/notdir", "x")
	c := newChanges(t)
	cases := []struct {
		name string
		req  *pb.SystemChange
		want string
	}{
		{"not a disk", mountReq("/dev/sdz9", "/mnt/data", false, false), "not a disk or partition"},
		{"swap", mountReq("/dev/sda2", "/mnt/data", false, false), "no filesystem to mount"},
		{"encrypted", mountReq("/dev/sda3", "/mnt/data", false, false), "no filesystem to mount"},
		{"no filesystem", mountReq("/dev/sda4", "/mnt/data", false, false), "no filesystem to mount"},
		{"already mounted", mountReq("/dev/sdc1", "/mnt/data", false, false), "already mounted at /mnt/old"},
		{"mountpoint busy", mountReq("/dev/sda1", "/mnt/old", false, false), "already has something mounted"},
		{"folder with files", mountReq("/dev/sda1", "/mnt/full", false, false), "files in it"},
		{"not a folder", mountReq("/dev/sda1", "/mnt/notdir", false, false), "not a folder"},
	}
	for _, tc := range cases {
		plan, err := c.plan(context.Background(), me.sysEnv, tc.req)
		require.NoError(t, err, tc.name)
		assert.Contains(t, plan.Refused, tc.want, tc.name)
	}
	for _, cmd := range me.commands() {
		assert.NotContains(t, cmd, "mount ", "a plan never mounts")
	}
}

func TestMountRequestsAreCheckedBeforeAnything(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	for _, req := range []*pb.SystemChange{
		mountReq("/dev/sda1", "/etc", false, false),
		mountReq("/dev/sda1", "/mnt", false, false),
		mountReq("/dev/sda1", "/mnt/../etc", false, false),
		mountReq("/dev/sda1", "mnt/data", false, false),
		mountReq("/dev/sda1", "/mnt/da ta", false, false),
		mountReq("/dev/sda1", "/mnt/data;rm", false, false),
		mountReq("sda1", "/mnt/data", false, false),
		mountReq("/dev/sda1 /dev/sdb", "/mnt/data", false, false),
		mountReq("/dev/../etc/passwd", "/mnt/data", false, false),
		{Kind: "mount", StorageAction: "format", Device: "/dev/sda1", Mountpoint: "/mnt/data"},
	} {
		_, err := c.plan(context.Background(), me.sysEnv, req)
		assert.Equal(t, codes.InvalidArgument, code(err), "%+v", req)
	}
}

func TestMountOfTheBootDiskIsRefused(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	plan, err := c.plan(context.Background(), me.sysEnv, mountReq("/dev/mmcblk0", "/mnt/data", false, false))
	require.NoError(t, err)
	assert.NotEmpty(t, plan.Refused)
}

func TestMountAppliesAndTheRollbackUnmounts(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	plan, err := c.plan(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", false, true))
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	assert.Contains(t, plan.After, "nosuid,nodev,ro")
	st, err := c.apply(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", false, true), 1)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	assert.Contains(t, me.mounts(), "/dev/sda1 /mnt/data")
	assert.Contains(t, strings.Join(me.commands(), "\n"), "mount -o nosuid,nodev,ro /dev/sda1 /mnt/data")
	_, err = os.Stat(filepath.Join(me.fs.root, "mnt/data"))
	assert.NoError(t, err, "the folder was made")
	assert.Equal(t, "# /etc/fstab\nUUID=aaaa-1 / ext4 defaults 0 1\n", me.fstab(), "not kept across restarts unless asked")

	require.Eventually(t, func() bool { g, _ := c.get(me.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	assert.NotContains(t, me.mounts(), "/mnt/data", "the rollback unmounted it")
	_, err = os.Stat(filepath.Join(me.fs.root, "mnt/data"))
	assert.True(t, os.IsNotExist(err), "and removed the folder it made")
}

func TestMountThatKeepsAcrossRestartsWritesACheckedFstabLine(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	plan, err := c.plan(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", true, false))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(plan.Steps, "\n"), "fstab")
	st, err := c.apply(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", true, false), 60)
	require.NoError(t, err)
	assert.Equal(t, "# /etc/fstab\nUUID=aaaa-1 / ext4 defaults 0 1\nUUID=1111-2222 /mnt/data ext4 nosuid,nodev,nofail,x-systemd.device-timeout=10 0 2\n", me.fstab())
	assert.Contains(t, strings.Join(me.commands(), "\n"), "findmnt --verify --tab-file")
	done, err := c.confirm(me.sysEnv, st.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeDone, done.State)
}

func TestAFailedMountLeavesNothingBehind(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	me.failMount = true
	c := newChanges(t)
	_, err := c.apply(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", true, false), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "wrong fs type")
	_, statErr := os.Stat(filepath.Join(me.fs.root, "mnt/data"))
	assert.True(t, os.IsNotExist(statErr), "the folder it made is removed again")
	assert.NotContains(t, me.fstab(), "mnt/data")
}

func TestAnFstabLineThatFindmntRejectsIsNeverWritten(t *testing.T) {
	assert.NoError(t, checkFstabLine(context.Background(), newMountEnv(t, baseProcMounts).sysEnv, "UUID=1 /mnt/x ext4 nofail 0 2"))
	err := checkFstabLine(context.Background(), newMountEnv(t, baseProcMounts).sysEnv, "BAD line")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse error")
	assert.Equal(t, "UUID=1111-2222 /mnt/x ext4 ro,nosuid,nodev,nofail,x-systemd.device-timeout=10 0 2", strings.Replace(fstabLine("1111-2222", "/mnt/x", "ext4", false), "nosuid,nodev,nofail", "ro,nosuid,nodev,nofail", 1))
	assert.Contains(t, fstabLine("1111-2222", "/mnt/a b", "ext4", true), `/mnt/a\040b`)
	assert.Contains(t, fstabLine("1111-2222", "/mnt/x", "ext4", true), "nosuid,nodev,ro,nofail")
}

func TestPersistedMountRefusesAnExistingFstabLineForTheFolder(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	writeFile(t, me.fs.root, "etc/fstab", "UUID=zzzz /mnt/data ext4 defaults 0 2\n")
	c := newChanges(t)
	_, err := c.apply(context.Background(), me.sysEnv, mountReq("/dev/sda1", "/mnt/data", true, false), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already has a line")
	assert.NotContains(t, me.mounts(), "/mnt/data", "and the mount that was made is undone")
}

func TestUnmountRefusals(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	cases := map[string]string{
		"/":                   "part of the system",
		"/var/lib/pi-agent":   "holds data the node",
		"/mnt/old":            "is mounted inside it",
		"/mnt/missing":        "is not mounted",
		"/var/lib/pi-agent/x": "is not mounted",
	}
	for mp, want := range cases {
		plan, err := c.plan(context.Background(), me.sysEnv, unmountReq(mp, false))
		require.NoError(t, err, mp)
		assert.Contains(t, plan.Refused, want, mp)
	}
	plan, err := c.plan(context.Background(), me.sysEnv, unmountReq("/boot/firmware", false))
	require.NoError(t, err)
	assert.Contains(t, plan.Refused, "part of the system")
}

func TestUnmountIsNeverForcedAndTheRollbackRemountsWithTheSameOptions(t *testing.T) {
	me := newMountEnv(t, "/dev/mmcblk0p2 / ext4 rw 0 0\n/dev/sdc1 /mnt/old ext4 rw,nosuid,nodev 0 0\nnas:/export /mnt/nas nfs4 rw,vers=4.2 0 0\n")
	writeFile(t, me.fs.root, "etc/fstab", "UUID=aaaa-1 / ext4 defaults 0 1\nUUID=cccc /mnt/old ext4 defaults,nofail 0 2\n")
	c := newChanges(t)
	plan, err := c.plan(context.Background(), me.sysEnv, unmountReq("/mnt/old", true))
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	assert.Contains(t, strings.Join(plan.Steps, "\n"), "never forced")
	st, err := c.apply(context.Background(), me.sysEnv, unmountReq("/mnt/old", true), 1)
	require.NoError(t, err)
	assert.NotContains(t, me.mounts(), "/mnt/old")
	assert.Contains(t, me.fstab(), "# removed by pi-controller")
	for _, cmd := range me.commands() {
		assert.NotContains(t, cmd, "umount -f")
		assert.NotContains(t, cmd, "umount -l")
	}
	require.Eventually(t, func() bool { g, _ := c.get(me.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 5*time.Second, 20*time.Millisecond)
	assert.Contains(t, me.mounts(), "/dev/sdc1 /mnt/old")
	assert.Contains(t, strings.Join(me.commands(), "\n"), "mount -t ext4 -o rw,nosuid,nodev /dev/sdc1 /mnt/old")
	assert.Equal(t, "UUID=aaaa-1 / ext4 defaults 0 1\nUUID=cccc /mnt/old ext4 defaults,nofail 0 2\n", me.fstab(), "the fstab line is back too")
}

func TestUnmountOfANetworkShareWarnsThatRollbackMayNotRemount(t *testing.T) {
	me := newMountEnv(t, baseProcMounts)
	c := newChanges(t)
	plan, err := c.plan(context.Background(), me.sysEnv, unmountReq("/mnt/nas", false))
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	assert.Contains(t, strings.Join(plan.Warnings, "\n"), "network share")
}

func TestUnmountThatTheKernelRefusesBecauseItIsBusyFails(t *testing.T) {
	me := newMountEnv(t, "/dev/mmcblk0p2 / ext4 rw 0 0\n/dev/sdc1 /mnt/old ext4 rw 0 0\n")
	inner := me.run
	me.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == umountCmd {
			return []byte("target is busy"), errors.New("exit 32")
		}
		return inner(ctx, name, args...)
	}
	c := newChanges(t)
	_, err := c.apply(context.Background(), me.sysEnv, unmountReq("/mnt/old", false), 60)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "busy")
	assert.Contains(t, me.mounts(), "/mnt/old", "still mounted")
}

func TestMountpointsAndPartitionNames(t *testing.T) {
	_, err := cleanMountpoint("/mnt/a//b")
	assert.Error(t, err)
	p, err := cleanMountpoint("/mnt/data/")
	require.NoError(t, err)
	assert.Equal(t, "/mnt/data", p)
	for in, want := range map[string]string{"/dev/sda1": "/dev/sda", "/dev/nvme0n1p2": "/dev/nvme0n1", "/dev/mmcblk0p1": "/dev/mmcblk0", "/dev/sda": "/dev/sda", "/dev/mmcblk0": "/dev/mmcblk0"} {
		assert.Equal(t, want, wholeDisk(in), in)
	}
}
