package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// raidLab is the LVM lab (its disks and partitions) with mdadm and an md0 raid1 made of sdd1 and sde1.
type raidLab struct {
	*lvmLab
	t *testing.T
}

func (l *raidLab) sysfs(rel string) string { return filepath.Join(l.fs.root, "sys/block", rel) }

func (l *raidLab) setAttr(array, attr, v string) {
	l.t.Helper()
	writeFile(l.t, l.fs.root, "sys/block/"+array+"/md/"+attr, v+"\n")
}

func (l *raidLab) addMember(array, dev, state string, slot int) {
	l.t.Helper()
	writeFile(l.t, l.fs.root, "sys/block/"+array+"/md/dev-"+dev+"/state", state+"\n")
	writeFile(l.t, l.fs.root, "sys/block/"+array+"/md/dev-"+dev+"/slot", map[bool]string{true: "none", false: string(rune('0' + slot))}[slot < 0]+"\n")
}

func newRaidLab(t *testing.T) *raidLab {
	t.Helper()
	l := &raidLab{lvmLab: newLvmLab(t), t: t}
	has := l.has
	l.has = func(b string) bool { return b == "mdadm" || has(b) }
	l.setAttr("md0", "level", "raid1")
	l.setAttr("md0", "array_state", "clean")
	l.setAttr("md0", "raid_disks", "2")
	l.setAttr("md0", "sync_action", "idle")
	l.addMember("md0", "sdd1", "in_sync", 0)
	l.addMember("md0", "sde1", "in_sync", 1)
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block/md0/holders"), 0o755))
	l.parts["/dev/md0"] = fmtNode{Name: "md0", Path: "/dev/md0", Type: "raid1", Size: flexInt(100 * mib)}
	inner := l.lvmLab.fake
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != "mdadm" {
			return inner(ctx, name, args...)
		}
		if err := ctx.Err(); err != nil {
			return nil, err // a command given a context that has run out does not run
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		key := "mdadm " + strings.Join(args, " ")
		l.cmds = append(l.cmds, key)
		if l.failOn != "" && strings.HasPrefix(key, l.failOn) {
			return []byte("mdadm: boom"), errors.New("exit status 1")
		}
		switch {
		case args[0] == "--create":
			array := strings.TrimPrefix(args[1], "/dev/md/")
			for _, a := range args {
				if strings.HasPrefix(a, "--level=") {
					l.setAttr("md127", "level", "raid"+strings.TrimPrefix(a, "--level="))
				}
			}
			l.setAttr("md127", "array_state", "clean")
			for _, d := range args {
				if strings.HasPrefix(d, "/dev/sd") {
					l.addMember("md127", strings.TrimPrefix(d, "/dev/"), "in_sync", 0)
					l.fstype[d] = "linux_raid_member"
				}
			}
			require.NoError(l.t, os.MkdirAll(filepath.Join(l.fs.root, "dev/md"), 0o755))
			require.NoError(l.t, os.Symlink("../md127", filepath.Join(l.fs.root, "dev/md", array)))
		case args[0] == "--zero-superblock":
			delete(l.fstype, args[1])
		case args[0] == "--stop":
			require.NoError(l.t, os.RemoveAll(l.sysfs(strings.TrimPrefix(args[1], "/dev/")+"/md")))
		case len(args) == 3 && args[1] == "--add":
			l.addMember(strings.TrimPrefix(args[0], "/dev/"), strings.TrimPrefix(args[2], "/dev/"), "spare", -1)
		case len(args) == 3 && args[1] == "--remove":
			require.NoError(l.t, os.RemoveAll(l.sysfs(strings.TrimPrefix(args[0], "/dev/")+"/md/dev-"+strings.TrimPrefix(args[2], "/dev/"))))
		}
		return nil, nil
	}
	l.run, l.runLong = run, run
	return l
}

func (l *raidLab) confirmed(t *testing.T, r *pb.RaidRequest) *pb.RaidRequest {
	t.Helper()
	p, err := planRaid(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	r.PlanDigest, r.Ack = p.Digest, true
	return r
}

func createReq(level string, devs ...string) *pb.RaidRequest {
	return &pb.RaidRequest{Action: "create", Array: "data", Level: level, Devices: devs}
}

func TestMakeAnArrayShowsTheIdsAndSizeAndWritesNothing(t *testing.T) {
	l := newRaidLab(t)
	l.parts["/dev/sdc2"] = fmtNode{Name: "sdc2", Path: "/dev/sdc2", Type: "part", Size: flexInt(500 * 1024 * mib), PartType: linuxData}
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block/sdc2/holders"), 0o755))
	p, err := planRaid(context.Background(), l.sysEnv, createReq("raid5", "/dev/sdb1", "/dev/sdb2", "/dev/sdc2"))
	require.NoError(t, err)
	require.Empty(t, p.Refusals, "%v", p.Refusals)
	require.Equal(t, int64(500*1024*mib)*2, p.SizeBytes, "raid5 of three: two members' worth, the smallest counts")
	require.Contains(t, strings.Join(p.Ids, "\n"), `serial "WD-9"`)
	require.Contains(t, strings.Join(p.Warnings, "\n"), "differ in size")
	require.Contains(t, p.Steps[0], "mdadm --create /dev/md/data --run --metadata=1.2 --level=5 --raid-devices=3 --name=data /dev/sdb1 /dev/sdb2 /dev/sdc2")
	require.Empty(t, l.ran())
}

func TestAnArrayNeedsTheLevelsMinimumUnusedPartitionsAndAFreeName(t *testing.T) {
	l := newRaidLab(t)
	for _, c := range []struct {
		r    *pb.RaidRequest
		want string
	}{
		{createReq("raid5", "/dev/sdb1", "/dev/sdb2"), "raid5 needs between 3 and 8"},
		{createReq("raid0", "/dev/sdb1", "/dev/sdb2"), "the level must be raid1"},
		{createReq("raid1", "/dev/sdb1", "/dev/sdb1"), "listed twice"},
		{createReq("raid1", "/dev/sdb1", "/dev/sdc1"), "is in use: it is mounted at /srv"},
		{createReq("raid1", "/dev/sdb1", "/dev/sdb"), "is a disk; a partition is used here"},
	} {
		p, err := planRaid(context.Background(), l.sysEnv, c.r)
		require.NoError(t, err)
		require.Contains(t, strings.Join(p.Refusals, "\n"), c.want, c.r)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "dev/md"), 0o755))
	require.NoError(t, os.Symlink("../md0", filepath.Join(l.fs.root, "dev/md/data")))
	p, _ := planRaid(context.Background(), l.sysEnv, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	require.Contains(t, strings.Join(p.Refusals, "\n"), "an array named data exists already")
	_, err := planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "create", Array: "../x", Level: "raid1"})
	require.ErrorContains(t, err, "must start with a letter")
	require.Empty(t, l.ran())
}

func TestMakeAnArrayNeedsTheTickAndTheDigestAndVerifiesWhatItMade(t *testing.T) {
	l := newRaidLab(t)
	req := createReq("raid1", "/dev/sdb2", "/dev/sdb1")
	_, err := applyRaid(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "confirm the plan")
	req.Ack, req.PlanDigest = true, "old"
	_, err = applyRaid(context.Background(), l.sysEnv, req)
	require.ErrorContains(t, err, "changed since you looked")
	require.Empty(t, l.ran())

	req = l.confirmed(t, createReq("raid1", "/dev/sdb2", "/dev/sdb1"))
	res, err := applyRaid(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.False(t, res.Undone)
	require.Equal(t, "mdadm --create /dev/md/data --run --metadata=1.2 --level=1 --raid-devices=2 --name=data /dev/sdb1 /dev/sdb2", l.ran())
	require.Contains(t, strings.Join(res.Steps, "\n"), "md127 is raid1 with the planned members")
}

func TestAFailedArrayThatIsProvablyOursIsStoppedAndWipedOtherwiseLeftAlone(t *testing.T) {
	l := newRaidLab(t)
	req := l.confirmed(t, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	// mdadm made the array and then reported a failure
	orig := l.run
	l.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := orig(ctx, name, args...)
		if name == "mdadm" && args[0] == "--create" {
			return []byte("mdadm: timed out"), errors.New("exit status 1")
		}
		return out, err
	}
	l.runLong = l.run
	res, err := applyRaid(context.Background(), l.sysEnv, req)
	require.Error(t, err)
	require.True(t, res.Undone)
	require.Contains(t, l.ran(), "mdadm --stop /dev/md127\nmdadm --zero-superblock /dev/sdb1\nmdadm --zero-superblock /dev/sdb2")

	// Another array under the same name, with other members, is not touched.
	l2 := newRaidLab(t)
	req = l2.confirmed(t, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	orig = l2.run
	l2.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "mdadm" && args[0] == "--create" {
			l2.setAttr("md5", "level", "raid1")
			l2.addMember("md5", "sdz1", "in_sync", 0)
			require.NoError(t, os.MkdirAll(filepath.Join(l2.fs.root, "dev/md"), 0o755))
			require.NoError(t, os.Symlink("../md5", filepath.Join(l2.fs.root, "dev/md/data")))
			return []byte("exists"), errors.New("exit status 1")
		}
		return orig(ctx, name, args...)
	}
	l2.runLong = l2.run
	res, err = applyRaid(context.Background(), l2.sysEnv, req)
	require.Error(t, err)
	require.False(t, res.Undone)
	require.NotContains(t, l2.ran(), "--stop")
	require.NotContains(t, l2.ran(), "--zero-superblock")
}

func TestAddASpareToAHealthyArray(t *testing.T) {
	l := newRaidLab(t)
	req := l.confirmed(t, &pb.RaidRequest{Action: "addspare", Array: "md0", Device: "/dev/sdb1"})
	res, err := applyRaid(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.Equal(t, "mdadm /dev/md0 --add /dev/sdb1", l.ran())
	require.Contains(t, strings.Join(res.Steps, "\n"), "/dev/sdb1 is a member (spare)")

	p, _ := planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "addspare", Array: "md0", Device: "/dev/sdc1"})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is in use")
	l.setAttr("md0", "level", "raid0")
	p, _ = planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "addspare", Array: "md0", Device: "/dev/sdb2"})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "a spare is added only to raid1")
}

func TestTakeAMemberOutKeepsTheArrayAliveAndWaitsForASyncToEnd(t *testing.T) {
	l := newRaidLab(t)
	rm := func(dev string) *pb.RaidRequest { return &pb.RaidRequest{Action: "remove", Array: "md0", Device: dev} }
	p, _ := planRaid(context.Background(), l.sysEnv, rm("/dev/sdd1"))
	require.Empty(t, p.Refusals, "a raid1 of two works on one member")
	require.Contains(t, strings.Join(p.Warnings, "\n"), "runs without this member")

	l.setAttr("md0", "raid_disks", "2")
	l.addMember("md0", "sde1", "faulty", 1)
	p, _ = planRaid(context.Background(), l.sysEnv, rm("/dev/sdd1"))
	require.Contains(t, strings.Join(p.Refusals, "\n"), "would leave 0 working members of 2")
	p, _ = planRaid(context.Background(), l.sysEnv, rm("/dev/sde1"))
	require.Empty(t, p.Refusals, "a failed member can always be taken out")
	p, _ = planRaid(context.Background(), l.sysEnv, rm("/dev/sdz1"))
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is not a member of md0")

	l.addMember("md0", "sde1", "in_sync", 1)
	l.setAttr("md0", "sync_action", "recover")
	p, _ = planRaid(context.Background(), l.sysEnv, rm("/dev/sdd1"))
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is busy (recover)")
}

func TestARaid5LosesNoMoreThanOneMember(t *testing.T) {
	l := newRaidLab(t)
	l.setAttr("md0", "level", "raid5")
	l.setAttr("md0", "raid_disks", "3")
	l.addMember("md0", "sdf1", "in_sync", 2)
	l.addMember("md0", "sde1", "faulty", 1)
	p, _ := planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "remove", Array: "md0", Device: "/dev/sdd1"})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "would leave 1 working members of 3")
	l.addMember("md0", "sde1", "in_sync", 1)
	req := l.confirmed(t, &pb.RaidRequest{Action: "remove", Array: "md0", Device: "/dev/sdd1"})
	res, err := applyRaid(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.Equal(t, "mdadm /dev/md0 --fail /dev/sdd1\nmdadm /dev/md0 --remove /dev/sdd1", l.ran())
	require.Contains(t, strings.Join(res.Steps, "\n"), "the device is gone")
}

func TestStopAnArrayOnlyWhenNothingUsesIt(t *testing.T) {
	l := newRaidLab(t)
	stop := &pb.RaidRequest{Action: "stop", Array: "md0"}
	l.addMember("md0", "sde1", "in_sync", 1)
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/mapper/sysvg-root / ext4 rw 0 0\n/dev/md0 /data ext4 rw 0 0\n")
	p, _ := planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is mounted at /data")
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/mapper/sysvg-root / ext4 rw 0 0\n")
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block/md0/holders/dm-3"), 0o755))
	p, _ = planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is used by dm-3")
	require.NoError(t, os.RemoveAll(filepath.Join(l.fs.root, "sys/class/block/md0/holders/dm-3")))
	writeFile(t, l.fs.root, "etc/fstab", "/dev/md0 /data ext4 defaults 0 2\n")
	p, _ = planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is listed in /etc/fstab")
	writeFile(t, l.fs.root, "etc/fstab", "# nothing\n")

	req := l.confirmed(t, stop)
	_, err := applyRaid(context.Background(), l.sysEnv, req)
	require.NoError(t, err)
	require.Equal(t, "mdadm --stop /dev/md0", l.ran())
}

func TestTheArrayThatHoldsTheRootFileSystemIsNeverChanged(t *testing.T) {
	l := newRaidLab(t)
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/md0 / ext4 rw 0 0\n")
	for _, r := range []*pb.RaidRequest{{Action: "stop", Array: "md0"}, {Action: "remove", Array: "md0", Device: "/dev/sdd1"}, {Action: "addspare", Array: "md0", Device: "/dev/sdb1"}} {
		p, err := planRaid(context.Background(), l.sysEnv, r)
		require.NoError(t, err)
		require.Contains(t, strings.Join(p.Refusals, "\n"), "holds the root file system", r.Action)
	}
	l.has = func(b string) bool { return false }
	_, err := planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "stop", Array: "md0"})
	require.ErrorContains(t, err, "mdadm is not installed")
}

func TestAStopIsRefusedForSwapAndForAnArraySomethingHasOpen(t *testing.T) {
	l := newRaidLab(t)
	stop := &pb.RaidRequest{Action: "stop", Array: "md0"}
	writeFile(t, l.fs.root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n/dev/md0 partition 1000 0 -2\n")
	p, _ := planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is used as swap")
	writeFile(t, l.fs.root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")
	writeFile(t, l.fs.root, "proc/4321/comm", "postgres\n")
	l.open["/dev/md0"] = "/dev/md0: 4321m"
	p, _ = planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "is open by postgres (pid 4321)")
	delete(l.open, "/dev/md0")
	l.has = func(b string) bool { return b != "fuser" && (b == "mdadm" || b == "lsblk" || b == "blkid") }
	p, _ = planRaid(context.Background(), l.sysEnv, stop)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "fuser (the psmisc package) is not installed")
	require.Empty(t, l.ran())
}

func TestTheCleanUpAfterAFailedMakeStillRunsWhenTheTimeForTheChangeRanOut(t *testing.T) {
	l := newRaidLab(t)
	req := l.confirmed(t, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := l.run
	l.run = func(c context.Context, name string, args ...string) ([]byte, error) {
		out, err := orig(c, name, args...)
		if name == "mdadm" && args[0] == "--create" {
			cancel() // the time for the change runs out right after mdadm made the array
			return out, errors.New("signal: killed")
		}
		return out, err
	}
	l.runLong = l.run
	res, err := applyRaid(ctx, l.sysEnv, req)
	require.Error(t, err)
	require.True(t, res.Undone, "%v", res.Steps)
	require.Contains(t, l.ran(), "mdadm --stop /dev/md127")
	require.Contains(t, l.ran(), "mdadm --zero-superblock /dev/sdb1")
}

func TestARaidSignatureLeftByAFailedMakeIsErasedOnlyWhereItIsOurs(t *testing.T) {
	l := newRaidLab(t)
	req := l.confirmed(t, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	orig := l.run
	l.run = func(c context.Context, name string, args ...string) ([]byte, error) {
		if name == "mdadm" && args[0] == "--create" {
			// mdadm wrote its metadata to sdb1 and then gave up before there was an array; sdb2 was never touched
			l.mu.Lock()
			l.fstype["/dev/sdb1"] = "linux_raid_member"
			l.cmds = append(l.cmds, "mdadm "+strings.Join(args, " "))
			l.mu.Unlock()
			return []byte("mdadm: failed"), errors.New("exit status 1")
		}
		return orig(c, name, args...)
	}
	l.runLong = l.run
	res, err := applyRaid(context.Background(), l.sysEnv, req)
	require.Error(t, err)
	require.True(t, res.Undone)
	require.Contains(t, l.ran(), "mdadm --zero-superblock /dev/sdb1")
	require.NotContains(t, l.ran(), "--zero-superblock /dev/sdb2")
	require.NotContains(t, l.ran(), "--stop")

	// A device that is a member of a running array is not touched, whatever blkid says.
	l2 := newRaidLab(t)
	req = l2.confirmed(t, createReq("raid1", "/dev/sdb1", "/dev/sdb2"))
	orig = l2.run
	l2.run = func(c context.Context, name string, args ...string) ([]byte, error) {
		if name == "mdadm" && args[0] == "--create" {
			l2.mu.Lock()
			l2.fstype["/dev/sdb1"] = "linux_raid_member"
			l2.addMember("md0", "sdb1", "in_sync", 2)
			l2.mu.Unlock()
			return []byte("mdadm: failed"), errors.New("exit status 1")
		}
		return orig(c, name, args...)
	}
	l2.runLong = l2.run
	res, err = applyRaid(context.Background(), l2.sysEnv, req)
	require.Error(t, err)
	require.False(t, res.Undone)
	require.NotContains(t, l2.ran(), "--zero-superblock")
	require.Contains(t, strings.Join(res.Steps, "\n"), "member of a running array")
}

func TestACountOfDevicesThatCannotBeReadRefusesInsteadOfSwitchingTheCheckOff(t *testing.T) {
	l := newRaidLab(t)
	require.NoError(t, os.Remove(filepath.Join(l.fs.root, "sys/block/md0/md/raid_disks")))
	p, err := planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "remove", Array: "md0", Device: "/dev/sdd1"})
	require.NoError(t, err)
	require.Contains(t, strings.Join(p.Refusals, "\n"), "could not be read")
	writeFile(t, l.fs.root, "sys/block/md0/md/raid_disks", "999999\n")
	p, _ = planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "remove", Array: "md0", Device: "/dev/sdd1"})
	require.Contains(t, strings.Join(p.Refusals, "\n"), "could not be read")
	writeFile(t, l.fs.root, "sys/block/md0/md/raid_disks", "2\n")
	p, _ = planRaid(context.Background(), l.sysEnv, &pb.RaidRequest{Action: "remove", Array: "md0", Device: "/dev/sdd1"})
	require.Empty(t, p.Refusals)
}
