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

// realLoopDisk makes a loop device with a partition table that real sfdisk writes (PI_PARTITION_REAL=1, as root, with
// losetup, sfdisk, lsblk and blkid). Only the loop device the test made is ever written.
func realLoopDisk(t *testing.T, script string) string {
	t.Helper()
	if os.Getenv("PI_PARTITION_REAL") != "1" {
		t.Skip("set PI_PARTITION_REAL=1 (as root, with losetup, sfdisk, lsblk and blkid) to run against a real loop device")
	}
	for _, b := range []string{"losetup", "sfdisk", "lsblk", "blkid"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	img := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(img, nil, 0o600))
	require.NoError(t, os.Truncate(img, 256<<20))
	out, err := exec.Command("losetup", "-f", "--show", "-P", img).Output()
	if err != nil {
		t.Skip("no loop device could be made here: " + err.Error())
	}
	dev := strings.TrimSpace(string(out))
	require.Regexp(t, `^/dev/loop[0-9]+$`, dev)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev).Run() })
	back, err := exec.Command("losetup", "-nO", "BACK-FILE", dev).Output()
	require.NoError(t, err)
	require.Equal(t, img, strings.TrimSpace(string(back)), "this is not the loop device the test made; stopping")
	cmd := exec.Command("sfdisk", dev)
	cmd.Stdin = strings.NewReader(script)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sfdisk: %v: %s", err, o)
	}
	old := formatAllowLoop
	formatAllowLoop = true
	t.Cleanup(func() { formatAllowLoop = old })
	return dev
}

func realPartitionRun(t *testing.T, e sysEnv, r *pb.PartitionRequest) *pb.PartitionResult {
	t.Helper()
	p, err := planPartition(context.Background(), e, r)
	require.NoError(t, err)
	require.Empty(t, p.Refusals, "%v", p.Refusals)
	r.Serial, r.Wwn, r.PlanDigest, r.Ack = p.Serial, p.Wwn, p.Digest, true
	res, err := applyPartition(context.Background(), e, r)
	require.NoError(t, err, "%+v", res)
	return res
}

func realPartitionEnv(t *testing.T) sysEnv {
	e := realSysEnv()
	old := partitionTableDir
	partitionTableDir = filepath.Join(t.TempDir(), "tables")
	t.Cleanup(func() { partitionTableDir = old })
	return e
}

// TestRealPartitionChangesOnAGPTLoopDisk adds a partition, renames it and sets its type with real sfdisk, then puts
// the saved table back and checks it is the table that was saved.
func TestRealPartitionChangesOnAGPTLoopDisk(t *testing.T) {
	dev := realLoopDisk(t, "label: gpt\nsize=32MiB, type=L, name=\"first\"\n")
	e := realPartitionEnv(t)
	doc, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, doc.Table.Partitions, 1)
	gaps := freeGaps(doc, 512, 256<<20/512)
	require.NotEmpty(t, gaps)

	res := realPartitionRun(t, e, &pb.PartitionRequest{Action: "add", Disk: dev, GapStartBytes: gaps[0].StartBytes, SizeBytes: 64 << 20, Label: "second", TypeId: "swap"})
	t.Logf("%+v", res)
	after, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, after.Table.Partitions, 2)
	assert.Equal(t, "second", after.Table.Partitions[1].Name)
	assert.EqualValues(t, 64<<20/512, after.Table.Partitions[1].Size)
	assert.EqualValues(t, 0, after.Table.Partitions[1].Start%2048, "aligned to 1 MiB")
	assert.Equal(t, "0657FD6D-A4AB-43C4-84E5-0933C84B4F4F", strings.ToUpper(after.Table.Partitions[1].Type))

	realPartitionRun(t, e, &pb.PartitionRequest{Action: "label", Disk: dev, Number: 2, Label: "renamed one"})
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "type", Disk: dev, Number: 2, TypeId: "linux"})
	after, err = readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	assert.Equal(t, "renamed one", after.Table.Partitions[1].Name)
	assert.Equal(t, "0FC63DAF-8483-4772-8E79-3D69D8477DE4", strings.ToUpper(after.Table.Partitions[1].Type))

	// The table saved before the add puts the disk back to one partition.
	require.NoError(t, restoreTable(context.Background(), e, dev, filepath.Join(partitionTableDir, mustOnlySaved(t, res))))
	back, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, back.Table.Partitions, 1)
	assert.Equal(t, "first", back.Table.Partitions[0].Name)
}

func mustOnlySaved(t *testing.T, res *pb.PartitionResult) string {
	t.Helper()
	return filepath.Base(res.SavedTable)
}

// TestRealPartitionAddOnADOSLoopDisk does the same add on a DOS table, which has no names.
func TestRealPartitionAddOnADOSLoopDisk(t *testing.T) {
	dev := realLoopDisk(t, "label: dos\nsize=32MiB, type=83\n")
	e := realPartitionEnv(t)
	doc, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	gaps := freeGaps(doc, 512, 256<<20/512)
	require.NotEmpty(t, gaps)
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "add", Disk: dev, GapStartBytes: gaps[0].StartBytes, SizeBytes: 16 << 20, TypeId: "swap"})
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "type", Disk: dev, Number: 2, TypeId: "83"})
	after, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, after.Table.Partitions, 2)
	assert.Equal(t, "83", after.Table.Partitions[1].Type)
}

// TestRealPartitionChangesOnADiskHeldByAMount runs the changes with real sfdisk while the loop device is mounted, the
// nearest a sandbox without partition devices gets to "a partition of this disk is mounted". The kernel here does
// not refuse sfdisk on a disk in use (a real kernel says "This disk is currently in use" unless --no-reread is
// given), so this proves that every write is accepted with --no-reread, that the restore works, and that what is
// mounted keeps working; it does not prove the refusal itself.
func TestRealPartitionChangesOnADiskHeldByAMount(t *testing.T) {
	dev := realLoopDisk(t, "label: dos\nstart=2048, size=32MiB, type=83\n")
	for _, b := range []string{"mkfs.ext4", "mount", "umount"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	// A file system on the whole device leaves the first sectors alone, so the table written there stays valid.
	require.NoError(t, exec.Command("mkfs.ext4", "-q", "-F", dev).Run())
	cmd := exec.Command("sfdisk", "--wipe", "never", dev)
	cmd.Stdin = strings.NewReader("label: dos\nstart=2048, size=32MiB, type=83\n")
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sfdisk: %v: %s", err, o)
	}
	mnt := filepath.Join(t.TempDir(), "mnt")
	require.NoError(t, os.MkdirAll(mnt, 0o755))
	if o, err := exec.Command("mount", dev, mnt).CombinedOutput(); err != nil {
		t.Skip("the device could not be mounted here: " + string(o))
	}
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })

	e := realPartitionEnv(t)
	doc, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	gaps := freeGaps(doc, 512, 256<<20/512)
	require.NotEmpty(t, gaps)
	res := realPartitionRun(t, e, &pb.PartitionRequest{Action: "add", Disk: dev, GapStartBytes: gaps[0].StartBytes, SizeBytes: 64 << 20})
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "type", Disk: dev, Number: 2, TypeId: "swap"})
	after, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, after.Table.Partitions, 2)
	assert.Equal(t, "82", after.Table.Partitions[1].Type)
	require.NoError(t, os.WriteFile(filepath.Join(mnt, "still-there"), []byte("x"), 0o600), "the mounted file system keeps working")

	require.NoError(t, restoreTable(context.Background(), e, dev, filepath.Join(partitionTableDir, mustOnlySaved(t, res))))
	back, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, back.Table.Partitions, 1)
}

// TestRealPartitionChangesOnADiskWithAMountedPartition is the case sfdisk refuses without --no-reread: a partition of
// the disk is mounted. Add, rename (of the mounted one too) and the restore must work, a type change of the mounted
// partition is refused, and what is mounted keeps working. It needs a kernel that makes partition devices for a
// loop device (a hosted CI runner does; some sandboxes do not, and then this fails rather than passes quietly).
func TestRealPartitionChangesOnADiskWithAMountedPartition(t *testing.T) {
	dev := realLoopDisk(t, "label: gpt\nsize=32MiB, type=L, name=\"first\"\n")
	for _, b := range []string{"mkfs.ext4", "mount", "umount"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	part := dev + "p1"
	require.Eventually(t, func() bool { _, err := os.Stat(part); return err == nil }, 10*time.Second, 100*time.Millisecond, "the kernel made no device for the first partition")
	require.NoError(t, exec.Command("mkfs.ext4", "-q", "-F", part).Run())
	mnt := filepath.Join(t.TempDir(), "mnt")
	require.NoError(t, os.MkdirAll(mnt, 0o755))
	require.NoError(t, exec.Command("mount", part, mnt).Run())
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })

	// What sfdisk itself does is only logged: util-linux 2.39 writes the table and says that re-reading it failed
	// ("Device or resource busy") instead of refusing, so the kernel keeps the old table until it is told.
	o, err := exec.Command("sfdisk", "--part-label", dev, "1", "plain").CombinedOutput()
	t.Logf("plain sfdisk on a disk in use: %v: %s", err, strings.TrimSpace(string(o)))
	_ = exec.Command("sfdisk", "--no-reread", "--part-label", dev, "1", "first").Run()

	e := realPartitionEnv(t)
	doc, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	gaps := freeGaps(doc, 512, 256<<20/512)
	require.NotEmpty(t, gaps)

	res := realPartitionRun(t, e, &pb.PartitionRequest{Action: "add", Disk: dev, GapStartBytes: gaps[0].StartBytes, SizeBytes: 64 << 20, Label: "second"})
	t.Logf("%v", res.Steps)
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "label", Disk: dev, Number: 2, Label: "renamed"})
	realPartitionRun(t, e, &pb.PartitionRequest{Action: "label", Disk: dev, Number: 1, Label: "mounted-one"})
	after, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, after.Table.Partitions, 2)
	assert.Equal(t, "mounted-one", after.Table.Partitions[0].Name)
	assert.Equal(t, "renamed", after.Table.Partitions[1].Name)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the kernel lists the new partition", "partx told the kernel about the new partition, which partprobe does not while another partition is mounted")

	p, err := planPartition(context.Background(), e, &pb.PartitionRequest{Action: "type", Disk: dev, Number: 1, TypeId: "swap"})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "is not changed while it is mounted at "+mnt)

	require.NoError(t, os.WriteFile(filepath.Join(mnt, "still-there"), []byte("x"), 0o600), "the mounted file system keeps working")

	require.NoError(t, restoreTable(context.Background(), e, dev, filepath.Join(partitionTableDir, mustOnlySaved(t, res))))
	back, err := readSfdisk(context.Background(), e, dev)
	require.NoError(t, err)
	require.Len(t, back.Table.Partitions, 1)
	assert.Equal(t, "first", back.Table.Partitions[0].Name)
	// What a restore does not do is recorded here: the kernel still lists the partition that was added, although the
	// disk's table no longer has it, until it is told (partx --update) or the node restarts. The agent's own restore
	// only happens before the kernel is told, so this is the hand restore its failure message describes.
	_, err = os.Stat(dev + "p2")
	assert.NoError(t, err, "the kernel still lists partition 2 after the table was put back with --no-reread")
}
