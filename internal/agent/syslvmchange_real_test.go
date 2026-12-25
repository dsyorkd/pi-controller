package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// TestRealLvmOnALoopDevice makes a volume group on a loop device that the test makes itself, with the real LVM
// tools; where the kernel has device-mapper it also makes a volume with a file system and makes it larger. It
// never touches anything else. Run it as root with PI_LVM_REAL=1, in a throwaway container (lvm2, util-linux,
// psmisc, e2fsprogs).
func TestRealLvmOnALoopDevice(t *testing.T) {
	if os.Getenv("PI_LVM_REAL") != "1" {
		t.Skip("set PI_LVM_REAL=1 (as root, with lvm2, losetup, lsblk, fuser, mkfs.ext4) to run against a real loop device")
	}
	for _, b := range []string{"losetup", "lsblk", "blkid", "fuser", "pvcreate", "vgcreate", "vgs", "lvs"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	img := filepath.Join(t.TempDir(), "pv.img")
	require.NoError(t, os.WriteFile(img, nil, 0o600))
	require.NoError(t, os.Truncate(img, 256<<20))
	out, err := exec.Command("losetup", "-f", "--show", img).Output()
	if err != nil {
		t.Skip("no loop device could be made here: " + err.Error())
	}
	dev := strings.TrimSpace(string(out))
	require.Regexp(t, `^/dev/loop[0-9]+$`, dev)
	const vg = "pictltest"
	t.Cleanup(func() {
		_ = exec.Command("vgremove", "--yes", "-ff", vg).Run()
		_ = exec.Command("pvremove", "--yes", "-ff", dev).Run()
		_ = exec.Command("losetup", "-d", dev).Run()
	})
	back, err := exec.Command("losetup", "-nO", "BACK-FILE", dev).Output()
	require.NoError(t, err)
	require.Equal(t, img, strings.TrimSpace(string(back)), "this is not the loop device the test made; stopping")

	formatAllowLoop = true
	t.Cleanup(func() { formatAllowLoop = false })
	e := realSysEnv()
	ctx := context.Background()

	req := &pb.LvmRequest{Action: "createvg", Vg: vg, Devices: []string{dev}}
	p, err := planLvm(ctx, e, req)
	require.NoError(t, err)
	t.Logf("plan: refusals=%v steps=%v ids=%v", p.Refusals, p.Steps, p.Ids)
	require.Empty(t, p.Refusals)
	req.PlanDigest, req.Ack = p.Digest, true
	res, err := applyLvm(ctx, e, req)
	require.NoError(t, err, "%v", res)
	t.Logf("steps: %v", res.Steps)

	groups, err := lvmGroups(ctx, e)
	require.NoError(t, err)
	g := findGroup(groups, vg)
	require.NotNil(t, g, "the group is listed")
	assert.Positive(t, g.extent)
	assert.Equal(t, "w", g.attr[:1])

	// A device that now holds a physical volume is refused for another group.
	p, err = planLvm(ctx, e, &pb.LvmRequest{Action: "createvg", Vg: "other", Devices: []string{dev}})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "LVM2_member")

	if misc, _ := os.ReadFile("/proc/misc"); !strings.Contains(string(misc), "device-mapper") {
		if os.Getenv("PI_LVM_REQUIRE_DM") == "1" {
			t.Fatal("this kernel has no device-mapper, so volumes were not made")
		}
		t.Skip("this kernel has no device-mapper, so volumes were not made")
	}
	for _, b := range []string{"lvcreate", "lvextend", "lvremove", "mkfs.ext4", "resize2fs", "fsadm", "dumpe2fs"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	req = &pb.LvmRequest{Action: "createlv", Vg: vg, Lv: "data", SizeBytes: 64 << 20, Fstype: "ext4"}
	p, err = planLvm(ctx, e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	req.PlanDigest, req.Ack = p.Digest, true
	res, err = applyLvm(ctx, e, req)
	require.NoError(t, err, "%v", res)

	assert.Equal(t, int64(64<<20), ext4Bytes(t, "/dev/mapper/"+vg+"-data"), "the new file system fills the new volume")

	req = &pb.LvmRequest{Action: "extendlv", Vg: vg, Lv: "data", SizeBytes: 32 << 20, GrowFs: true}
	p, err = planLvm(ctx, e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	req.PlanDigest, req.Ack = p.Digest, true
	res, err = applyLvm(ctx, e, req)
	require.NoError(t, err, "%v", res)
	lvs, err := lvmVolumes(ctx, e)
	require.NoError(t, err)
	l := findVolume(lvs, vg, "data")
	require.NotNil(t, l)
	assert.Equal(t, int64(96<<20), l.size)
	// A silently skipped -r would leave the volume larger and the file system as it was.
	assert.Equal(t, int64(96<<20), ext4Bytes(t, "/dev/mapper/"+vg+"-data"), "the file system was grown with the volume")
}

// ext4Bytes is the size of the file system on a device as dumpe2fs reads it from the superblock.
func ext4Bytes(t *testing.T, dev string) int64 {
	t.Helper()
	out, err := exec.Command("dumpe2fs", "-h", dev).Output()
	require.NoError(t, err)
	var blocks, size int64
	for _, l := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Block count":
			blocks, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		case "Block size":
			size, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	require.Positive(t, blocks)
	return blocks * size
}
