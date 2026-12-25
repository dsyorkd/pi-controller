package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// TestRealRaidOnLoopDevices makes a RAID1 array from loop devices that the test makes itself, with the real mdadm,
// adds a spare, takes a member out and stops the array. It never touches anything else. Run it as root with
// PI_RAID_REAL=1, in a throwaway container (mdadm, util-linux, psmisc) on a kernel with the md and raid1 modules.
func TestRealRaidOnLoopDevices(t *testing.T) {
	if os.Getenv("PI_RAID_REAL") != "1" {
		t.Skip("set PI_RAID_REAL=1 (as root, with mdadm, losetup, lsblk, fuser) to run against real loop devices")
	}
	for _, b := range []string{"losetup", "lsblk", "blkid", "fuser", "mdadm"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	if _, err := os.Stat("/proc/mdstat"); err != nil {
		if os.Getenv("PI_RAID_REQUIRE_MD") == "1" {
			t.Fatal("this kernel has no md driver, so arrays were not made")
		}
		t.Skip("this kernel has no md driver, so arrays were not made")
	}
	var devs []string
	for i := 0; i < 4; i++ {
		img := filepath.Join(t.TempDir(), "m.img")
		require.NoError(t, os.WriteFile(img, nil, 0o600))
		require.NoError(t, os.Truncate(img, 64<<20))
		out, err := exec.Command("losetup", "-f", "--show", img).Output()
		if err != nil {
			t.Skip("no loop device could be made here: " + err.Error())
		}
		dev := strings.TrimSpace(string(out))
		require.Regexp(t, `^/dev/loop[0-9]+$`, dev)
		back, err := exec.Command("losetup", "-nO", "BACK-FILE", dev).Output()
		require.NoError(t, err)
		require.Equal(t, img, strings.TrimSpace(string(back)), "this is not the loop device the test made; stopping")
		devs = append(devs, dev)
	}
	t.Cleanup(func() {
		_ = exec.Command("mdadm", "--stop", "/dev/md/pictltest").Run()
		for _, d := range devs {
			_ = exec.Command("mdadm", "--zero-superblock", d).Run()
			_ = exec.Command("losetup", "-d", d).Run()
		}
	})
	formatAllowLoop = true
	t.Cleanup(func() { formatAllowLoop = false })
	e := realSysEnv()
	ctx := context.Background()
	do := func(req *pb.RaidRequest) *pb.RaidResult {
		t.Helper()
		p, err := planRaid(ctx, e, req)
		require.NoError(t, err)
		t.Logf("plan %s: refusals=%v steps=%v", req.Action, p.Refusals, p.Steps)
		require.Empty(t, p.Refusals)
		req.PlanDigest, req.Ack = p.Digest, true
		res, err := applyRaid(ctx, e, req)
		require.NoError(t, err, "%v", res)
		t.Logf("steps: %v", res.Steps)
		return res
	}

	do(&pb.RaidRequest{Action: "create", Array: "pictltest", Level: "raid1", Devices: devs[:2]})
	name := raidKernelName(e, "pictltest")
	require.NotEmpty(t, name)
	assert.Equal(t, "raid1", raidSysfs(e, name, "level"))
	assert.Len(t, raidMembers(e, name), 2)

	// A device that is a member now is refused for another array.
	p, err := planRaid(ctx, e, &pb.RaidRequest{Action: "create", Array: "other", Level: "raid1", Devices: []string{devs[0], devs[2]}})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "linux_raid_member")

	// Taking a member out waits for the first sync to end; the arrays here are tiny.
	deadline := time.Now().Add(2 * time.Minute)
	for raidSysfs(e, name, "sync_action") != "idle" && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	do(&pb.RaidRequest{Action: "addspare", Array: name, Device: devs[2]})
	assert.Len(t, raidMembers(e, name), 3)
	do(&pb.RaidRequest{Action: "remove", Array: name, Device: devs[0]})
	assert.Len(t, raidMembers(e, name), 2)
	// The spare takes over and rebuilds; once that is done a member is replaced by a fourth device, and the array
	// keeps every member while the copy runs.
	waitIdle := func() {
		t.Helper()
		end := time.Now().Add(2 * time.Minute)
		for raidSysfs(e, name, "sync_action") != "idle" && time.Now().Before(end) {
			time.Sleep(time.Second)
		}
		require.Equal(t, "idle", raidSysfs(e, name, "sync_action"))
	}
	waitIdle()
	do(&pb.RaidRequest{Action: "replace", Array: name, Device: devs[1], NewDevice: devs[3]})
	var listed bool
	for _, m := range raidMembers(e, name) {
		listed = listed || m.Device == devs[3]
	}
	assert.True(t, listed, "the new device is a member")
	waitIdle()
	// The old member is failed by the kernel once the copy is done, and is then taken out like any other.
	do(&pb.RaidRequest{Action: "remove", Array: name, Device: devs[1]})
	assert.Len(t, raidMembers(e, name), 2)

	// Saving writes one marked line that mdadm itself accepts back.
	do(&pb.RaidRequest{Action: "saveconf", Array: name})
	conf, err := os.ReadFile(raidConfPath(e))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(conf), "# pi-controller"))
	assert.Contains(t, string(conf), "ARRAY /dev/md/pictltest")
	t.Cleanup(func() { _ = os.Remove(raidConfPath(e)) })

	do(&pb.RaidRequest{Action: "stop", Array: name})
	_, statErr := os.Stat("/sys/block/" + name + "/md")
	assert.True(t, os.IsNotExist(statErr), "the array is gone")
}
