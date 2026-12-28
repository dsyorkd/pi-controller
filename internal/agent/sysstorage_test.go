package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sysDisk makes one disk's sysfs entries; size is in 512-byte sectors.
func sysDisk(t *testing.T, root, name string, sectors int, parts ...string) {
	t.Helper()
	writeFile(t, root, "sys/block/"+name+"/size", formatInt(sectors)+"\n")
	writeFile(t, root, "sys/block/"+name+"/queue/logical_block_size", "512\n")
	diskDir := filepath.Join(root, "sys/devices/x/block", name)
	require.NoError(t, os.MkdirAll(diskDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/class/block"), 0o755))
	require.NoError(t, os.Symlink("../../devices/x/block/"+name, filepath.Join(root, "sys/class/block", name)))
	for _, p := range parts {
		writeFile(t, root, "sys/devices/x/block/"+name+"/"+p+"/partition", "1\n")
		require.NoError(t, os.Symlink("../../devices/x/block/"+name+"/"+p, filepath.Join(root, "sys/class/block", p)))
	}
}

func formatInt(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	return s
}

const piSfdisk = `{"partitiontable":{"label":"dos","id":"0x4c1d2e3f","device":"/dev/mmcblk0","unit":"sectors","sectorsize":512,"partitions":[
{"node":"/dev/mmcblk0p1","start":8192,"size":524288,"type":"c","bootable":true},
{"node":"/dev/mmcblk0p2","start":532480,"size":6000000,"type":"83"}]}}`

func piStorageEnv(t *testing.T) sysEnv {
	e := fakeEnv(t, []string{"sfdisk", "blkid"}, map[string]string{
		"sfdisk --json /dev/mmcblk0":        piSfdisk,
		"blkid -p -o export /dev/mmcblk0p1": "TYPE=vfat\nLABEL=bootfs\nUUID=A1B2-C3D4\n",
		"blkid -p -o export /dev/mmcblk0p2": "TYPE=ext4\nLABEL=rootfs\nUUID=0f0f\n",
	})
	sysDisk(t, e.fs.root, "mmcblk0", 31116288, "mmcblk0p1", "mmcblk0p2")
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/mmcblk0p1 /boot/firmware vfat rw 0 0\n/dev/mmcblk0p2 / ext4 rw 0 0\nproc /proc proc rw 0 0\n")
	writeFile(t, e.fs.root, "proc/swaps", "Filename\t\tType\t\tSize\tUsed\tPriority\n")
	return e
}

func TestAPiSdCardShowsItsTablePartitionsFileSystemsAndFreeSpace(t *testing.T) {
	r := collectStorageLayout(context.Background(), piStorageEnv(t))
	require.Len(t, r.Disks, 1)
	d := r.Disks[0]
	assert.Equal(t, "/dev/mmcblk0", d.Path)
	assert.Equal(t, "dos", d.Table)
	assert.True(t, d.TableKnown)
	assert.True(t, d.RootDisk, "the root file system is on this disk")
	require.Len(t, d.Partitions, 2)
	p1, p2 := d.Partitions[0], d.Partitions[1]
	assert.EqualValues(t, 1, p1.Number)
	assert.True(t, p1.Bootable)
	assert.Equal(t, "vfat", p1.Fstype)
	assert.Equal(t, "bootfs", p1.FsLabel)
	assert.Equal(t, []string{"/boot/firmware"}, p1.Mountpoints)
	assert.EqualValues(t, 8192*512, p1.StartBytes)
	assert.EqualValues(t, 6000000*512, p2.SizeBytes)
	assert.Equal(t, []string{"/"}, p2.Mountpoints)
	require.Len(t, d.Free, 2, "3 MiB before the first partition and the space after the last")
	assert.EqualValues(t, 2048*512, d.Free[0].StartBytes)
	assert.EqualValues(t, (8192-2048)*512, d.Free[0].SizeBytes)
	assert.EqualValues(t, (532480+6000000)*512, d.Free[1].StartBytes)
	assert.EqualValues(t, (31116288-532480-6000000)*512, d.Free[1].SizeBytes)
}

func TestADiskWithNoTableIsEmptyNotUnknown(t *testing.T) {
	e := fakeEnv(t, []string{"sfdisk", "blkid"}, nil)
	sysDisk(t, e.fs.root, "sdb", 2097152)
	fail := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "blkid" {
			return nil, os.ErrInvalid
		}
		return fail(ctx, name, args...)
	}
	// blkid failing for another reason than "found nothing" must not be read as an empty disk.
	d := collectStorageLayout(context.Background(), e).Disks[0]
	assert.False(t, d.TableKnown)
	assert.Contains(t, d.Note, "could not read")

	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "blkid" {
			return nil, exitStatusError(2)
		}
		return nil, exitStatusError(1)
	}
	d = collectStorageLayout(context.Background(), e).Disks[0]
	assert.True(t, d.TableKnown)
	assert.Empty(t, d.Table)
	assert.Empty(t, d.Partitions)
}

type exitStatusError int

func (e exitStatusError) Error() string { return "exit status " + formatInt(int(e)) }

func TestWithoutSfdiskTheDisksAreListedWithoutTablesAndTheViewSaysWhy(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	sysDisk(t, e.fs.root, "sda", 2097152)
	r := collectStorageLayout(context.Background(), e)
	require.Len(t, r.Disks, 1)
	assert.False(t, r.Disks[0].TableKnown)
	assert.False(t, r.SfdiskInstalled)
	assert.Contains(t, strings.Join(r.Warnings, " "), "sfdisk is not installed")
}

func TestLoopRamZramMappedAndOpticalDevicesAreNotListed(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	for _, n := range []string{"loop0", "ram0", "zram0", "dm-0", "md0", "sr0", "nbd0", "sda"} {
		sysDisk(t, e.fs.root, n, 2048)
	}
	r := collectStorageLayout(context.Background(), e)
	require.Len(t, r.Disks, 1)
	assert.Equal(t, "/dev/sda", r.Disks[0].Path)
}

func TestAHostilePartitionNameIsCleanedAndAnUnreadableAnswerIsNotShownAsATable(t *testing.T) {
	e := fakeEnv(t, []string{"sfdisk"}, map[string]string{"sfdisk --json /dev/sda": `{"partitiontable":{"label":"gpt","id":"X","firstlba":34,"lastlba":2097118,"sectorsize":512,"partitions":[{"node":"/dev/sda1","start":2048,"size":2000000,"type":"0FC63DAF-8483-4772-8E79-3D69D8477DE4","name":"evil\u202ename\nline"}]}}`})
	sysDisk(t, e.fs.root, "sda", 2097152, "sda1")
	p := collectStorageLayout(context.Background(), e).Disks[0].Partitions[0]
	assert.Equal(t, "evil name line", p.Label)

	e2 := fakeEnv(t, []string{"sfdisk"}, map[string]string{"sfdisk --json /dev/sda": "not json"})
	sysDisk(t, e2.fs.root, "sda", 2097152)
	d := collectStorageLayout(context.Background(), e2).Disks[0]
	assert.False(t, d.TableKnown)
	assert.Contains(t, d.Note, "could not be understood")
}

func TestAGptDiskListsFreeSpaceBetweenAndAfterPartitionsAndIgnoresGapsUnderOneMiB(t *testing.T) {
	doc := sfdiskDoc{}
	doc.Table.Label, doc.Table.FirstLBA, doc.Table.LastLBA = "gpt", 34, 1000000
	doc.Table.Partitions = []sfdiskPart{{Start: 2048, Size: 100000}, {Start: 200000, Size: 100000}, {Start: 300500, Size: 100}}
	gaps := freeGaps(doc, 512, 1000001)
	require.Len(t, gaps, 2, "34..2048 and 300000..300500 are under 1 MiB")
	assert.EqualValues(t, 102048*512, gaps[0].StartBytes)
	assert.EqualValues(t, (200000-102048)*512, gaps[0].SizeBytes)
	assert.EqualValues(t, 300600*512, gaps[1].StartBytes)
}

func TestLvmAndRaidMembersAreMarkedAndTheRootDiskIsFoundThroughLvm(t *testing.T) {
	e := fakeEnv(t, []string{"sfdisk", "blkid", "pvs", "vgs", "lvs", "mdadm"}, map[string]string{
		"sfdisk --json /dev/sda":       `{"partitiontable":{"label":"gpt","firstlba":34,"lastlba":2097118,"sectorsize":512,"partitions":[{"node":"/dev/sda1","start":2048,"size":2000000,"type":"E6D6D379-F507-44C2-A23C-238F2A3DF928"}]}}`,
		"blkid -p -o export /dev/sda1": "TYPE=LVM2_member\n",
		"pvs --readonly --reportformat json --units b --nosuffix -o pv_name,vg_name,pv_size,pv_free":                        `{"report":[{"pv":[{"pv_name":"/dev/sda1","vg_name":"vg-0","pv_size":"1024000000","pv_free":"0"}]}]}`,
		"vgs --readonly --reportformat json --units b --nosuffix -o vg_name,vg_size,vg_free,pv_count,lv_count":              `{"report":[{"vg":[{"vg_name":"vg-0","vg_size":"1024000000","vg_free":"0","pv_count":"1","lv_count":"2"}]}]}`,
		"lvs --readonly --reportformat json --units b --nosuffix -o lv_name,vg_name,lv_size,lv_attr,segtype,origin,pool_lv": `{"report":[{"lv":[{"lv_name":"root-fs","vg_name":"vg-0","lv_size":"900000000","lv_attr":"-wi-ao----","segtype":"linear","origin":"","pool_lv":""},{"lv":"x"}]}]}`,
	})
	sysDisk(t, e.fs.root, "sda", 2097152, "sda1")
	writeFile(t, e.fs.root, "sys/block/dm-0/dm/name", "vg--0-root--fs\n")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "sys/class/block/sda1/holders"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "sys/class/block/sda1/holders/dm-0"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "sys/class/block/dm-0/slaves/sda1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "sys/class/block/dm-0/dm"), 0o755))
	writeFile(t, e.fs.root, "sys/class/block/dm-0/dm/name", "vg--0-root--fs\n")
	require.NoError(t, os.MkdirAll(filepath.Join(e.fs.root, "dev/mapper"), 0o755))
	require.NoError(t, os.Symlink("../dm-0", filepath.Join(e.fs.root, "dev/mapper/vg--0-root--fs")))
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/mapper/vg--0-root--fs / ext4 rw 0 0\n")
	writeFile(t, e.fs.root, "proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")

	r := collectStorageLayout(context.Background(), e)
	require.True(t, r.LvmKnown, strings.Join(r.Warnings, ";"))
	assert.True(t, r.Disks[0].RootDisk, "the root file system is on a logical volume that sits on this disk")
	assert.Equal(t, []string{"lvm", "held by vg--0-root--fs"}, r.Disks[0].Partitions[0].UsedBy)
	require.Len(t, r.Pvs, 1)
	assert.Equal(t, "vg-0", r.Pvs[0].Vg)
	require.Len(t, r.Vgs, 1)
	assert.EqualValues(t, 2, r.Vgs[0].LvCount)
	require.GreaterOrEqual(t, len(r.Lvs), 1)
	lv := r.Lvs[0]
	assert.Equal(t, "root-fs", lv.Name)
	assert.True(t, lv.Active)
	assert.True(t, lv.Open)
	assert.Equal(t, []string{"/"}, lv.Mountpoints, "dashes in names are doubled in the mapper path")
}

func TestLvmToolsThatDoNotAnswerAreSaidSoAndNothingIsInvented(t *testing.T) {
	e := fakeEnv(t, []string{"pvs", "vgs", "lvs"}, nil)
	writeFile(t, e.fs.root, "sys/block/dm-0/dm/uuid", "LVM-abc\n")
	r := collectStorageLayout(context.Background(), e)
	assert.True(t, r.LvmInstalled)
	assert.False(t, r.LvmKnown)
	assert.Empty(t, r.Pvs)
	assert.Contains(t, strings.Join(r.Warnings, " "), "LVM tools did not answer")
}

func TestARaidArrayShowsLevelMembersDegradedStateAndProgress(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	root := e.fs.root
	writeFile(t, root, "proc/mdstat", "Personalities : [raid1]\n")
	writeFile(t, root, "etc/mdadm/mdadm.conf", "ARRAY /dev/md0\n")
	writeFile(t, root, "sys/block/md0/size", "2097152\n")
	for k, v := range map[string]string{"level": "raid1", "array_state": "active", "sync_action": "recover", "degraded": "1", "sync_completed": "1048576 / 2097152"} {
		writeFile(t, root, "sys/block/md0/md/"+k, v+"\n")
	}
	writeFile(t, root, "sys/block/md0/md/dev-sda1/state", "in_sync\n")
	writeFile(t, root, "sys/block/md0/md/dev-sda1/slot", "0\n")
	writeFile(t, root, "sys/block/md0/md/dev-sdb1/state", "spare\n")
	writeFile(t, root, "sys/block/md0/md/dev-sdb1/slot", "none\n")
	writeFile(t, root, "proc/self/mounts", "/dev/md0 /data ext4 rw 0 0\n")
	r := collectStorageLayout(context.Background(), e)
	require.True(t, r.RaidKnown)
	assert.True(t, r.MdadmConf)
	require.Len(t, r.Raids, 1)
	a := r.Raids[0]
	assert.Equal(t, "raid1", a.Level)
	assert.True(t, a.Degraded)
	assert.InDelta(t, 50.0, a.SyncPercent, 0.01)
	assert.EqualValues(t, 2097152*512, a.SizeBytes)
	assert.Equal(t, []string{"/data"}, a.Mountpoints)
	require.Len(t, a.Members, 2)
	assert.Equal(t, "/dev/sda1", a.Members[0].Device)
	assert.EqualValues(t, -1, a.Members[1].Slot)
	assert.Contains(t, strings.Join(r.Warnings, " "), "mdadm is not installed")
}

func TestARaidThatIsNotSyncingHasNoProgress(t *testing.T) {
	assert.EqualValues(t, -1, raidProgress("none"))
	assert.EqualValues(t, -1, raidProgress("1 / 0"))
	assert.EqualValues(t, -1, raidProgress(""))
}

func TestNodeWithoutAnySignOfLvmNeverRunsTheLvmTools(t *testing.T) {
	e := fakeEnv(t, []string{"sfdisk", "blkid", "pvs", "vgs", "lvs"}, nil)
	sysDisk(t, e.fs.root, "sda", 2097152, "sda1")
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "pvs", "vgs", "lvs":
			t.Errorf("%s was run on a node with no sign of LVM", name)
		case "sfdisk":
			return []byte(`{"partitiontable":{"label":"gpt","firstlba":34,"lastlba":2097118,"sectorsize":512,"partitions":[{"node":"/dev/sda1","start":2048,"size":2000000,"type":"X"}]}}`), nil
		case "blkid":
			return []byte("TYPE=ext4\n"), nil
		}
		return nil, os.ErrNotExist
	}
	r := collectStorageLayout(context.Background(), e)
	assert.True(t, r.LvmInstalled)
	assert.False(t, r.LvmKnown)
	assert.Empty(t, r.Warnings, "no LVM is not a problem to report")
}

func TestAMappedLvmDeviceOrAPhysicalVolumeOnAWholeDiskIsASignOfLvm(t *testing.T) {
	e := fakeEnv(t, []string{"pvs", "vgs", "lvs"}, nil)
	assert.False(t, hasLvmMappedDevice(e))
	writeFile(t, e.fs.root, "sys/block/dm-3/dm/uuid", "CRYPT-LUKS2-x\n")
	assert.False(t, hasLvmMappedDevice(e), "an encrypted mapping is not LVM")
	writeFile(t, e.fs.root, "sys/block/dm-0/dm/uuid", "LVM-abcdef\n")
	assert.True(t, hasLvmMappedDevice(e))

	e2 := fakeEnv(t, []string{"sfdisk", "blkid"}, nil)
	sysDisk(t, e2.fs.root, "sdb", 2097152)
	e2.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "blkid" {
			return []byte("TYPE=LVM2_member\n"), exitStatusError(2)
		}
		return nil, exitStatusError(1)
	}
	sc := newStorageContext(e2)
	readStorageDisk(context.Background(), e2, sc, "sdb")
	assert.True(t, sc.lvm)
}

func TestADiskThatIsNotRunningIsSkippedAndSaidSo(t *testing.T) {
	e := fakeEnv(t, []string{"sfdisk"}, nil)
	sysDisk(t, e.fs.root, "sda", 2097152)
	sysDisk(t, e.fs.root, "sdb", 2097152)
	writeFile(t, e.fs.root, "sys/block/sda/device/state", "running\n")
	writeFile(t, e.fs.root, "sys/block/sdb/device/state", "offline\n")
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		for _, a := range args {
			if a == "/dev/sdb" {
				t.Errorf("%s touched a disk that is offline", name)
			}
		}
		return nil, exitStatusError(1)
	}
	r := collectStorageLayout(context.Background(), e)
	require.Len(t, r.Disks, 2)
	assert.Contains(t, r.Disks[1].Note, "state as offline")
	assert.False(t, r.Disks[1].TableKnown)
	assert.Contains(t, strings.Join(r.Warnings, " "), "/dev/sdb: not read")
}

func TestWhenTheTimeRunsOutTheRestIsSkippedAndSaidSo(t *testing.T) {
	old := viewDeadline
	viewDeadline = 50 * time.Millisecond
	defer func() { viewDeadline = old }()
	e := fakeEnv(t, []string{"sfdisk"}, nil)
	sysDisk(t, e.fs.root, "sda", 2097152)
	sysDisk(t, e.fs.root, "sdb", 2097152)
	calls := 0
	e.run = func(ctx context.Context, name string, _ ...string) ([]byte, error) {
		calls++
		<-ctx.Done() // a stuck disk: nothing returns until the deadline
		return nil, ctx.Err()
	}
	start := time.Now()
	r := collectStorageLayout(context.Background(), e)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 1, calls, "after the deadline no further command is started")
	require.Len(t, r.Disks, 2)
	assert.Contains(t, r.Disks[1].Note, "ran out")
	assert.Contains(t, strings.Join(r.Warnings, " "), "/dev/sdb: not read")
}

func TestAPartitionWhoseFileSystemWasNotProbedForLackOfTimeIsSaidSo(t *testing.T) {
	old := viewDeadline
	viewDeadline = 50 * time.Millisecond
	defer func() { viewDeadline = old }()
	e := piStorageEnv(t)
	inner := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := inner(ctx, name, args...)
		if name == "sfdisk" {
			time.Sleep(120 * time.Millisecond) // the table is read, but the time is gone
		}
		return out, err
	}
	r := collectStorageLayout(context.Background(), e)
	require.Len(t, r.Disks, 1)
	d := r.Disks[0]
	require.Len(t, d.Partitions, 2)
	assert.Empty(t, d.Partitions[0].Fstype, "no probe was made")
	assert.Contains(t, d.Note, "not checked for a file system")
	assert.True(t, d.TableKnown)
}
