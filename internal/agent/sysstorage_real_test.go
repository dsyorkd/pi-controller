package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// TestRealStorageLayoutOfALoopDisk reads a GPT table that real sfdisk wrote on a loop device the test makes itself
// (PI_STORAGE_REAL=1, as root, with losetup and sfdisk). It only reads the device after making it; nothing else is touched.
func TestRealStorageLayoutOfALoopDisk(t *testing.T) {
	if os.Getenv("PI_STORAGE_REAL") != "1" {
		t.Skip("set PI_STORAGE_REAL=1 (as root, with losetup and sfdisk) to run against a real loop device")
	}
	for _, b := range []string{"losetup", "sfdisk"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	img := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(img, nil, 0o600))
	require.NoError(t, os.Truncate(img, 128<<20))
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
	cmd.Stdin = strings.NewReader("label: gpt\nsize=32MiB, type=L, name=\"data one\"\nsize=32MiB, type=S\n")
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sfdisk: %v: %s", err, o)
	}
	e := realSysEnv()
	d := readStorageDisk(context.Background(), e, newStorageContext(e), strings.TrimPrefix(dev, "/dev/"))
	t.Logf("%+v", d)
	require.True(t, d.TableKnown, d.Note)
	assert.Equal(t, "gpt", d.Table)
	require.Len(t, d.Partitions, 2)
	assert.EqualValues(t, 32<<20, d.Partitions[0].SizeBytes)
	assert.Equal(t, "data one", d.Partitions[0].Label)
	assert.EqualValues(t, 1, d.Partitions[0].Number)
	assert.EqualValues(t, 2, d.Partitions[1].Number)
	require.NotEmpty(t, d.Free, "about 64 MiB are left after the two partitions")
	last := d.Free[len(d.Free)-1]
	assert.Greater(t, last.SizeBytes, int64(60<<20))
	assert.Less(t, last.StartBytes+last.SizeBytes, d.SizeBytes+1)

	// A fresh disk with no table at all is "empty", not "unknown".
	img2 := filepath.Join(t.TempDir(), "empty.img")
	require.NoError(t, os.WriteFile(img2, nil, 0o600))
	require.NoError(t, os.Truncate(img2, 16<<20))
	out2, err := exec.Command("losetup", "-f", "--show", img2).Output()
	require.NoError(t, err)
	dev2 := strings.TrimSpace(string(out2))
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev2).Run() })
	d2 := readStorageDisk(context.Background(), e, newStorageContext(e), strings.TrimPrefix(dev2, "/dev/"))
	if _, err := exec.LookPath("blkid"); err == nil {
		assert.True(t, d2.TableKnown, d2.Note)
		assert.Empty(t, d2.Table)
	}

	// With the LVM tools: a volume group made on the second loop device shows up as the tools report it. (A logical
	// volume needs the kernel's device-mapper, which a plain container may lack, so none is made.)
	if _, err := exec.LookPath("vgcreate"); err == nil {
		if o, err := exec.Command("pvcreate", "-ff", "-y", dev2).CombinedOutput(); err != nil {
			t.Skipf("pvcreate: %v: %s", err, o)
		}
		require.NoError(t, exec.Command("vgcreate", "pictltest", dev2).Run())
		t.Cleanup(func() {
			_ = exec.Command("vgremove", "-f", "pictltest").Run()
			_ = exec.Command("pvremove", "-ff", "-y", dev2).Run()
		})
		// The loop device is not listed as a disk (loop devices never are), so the sign of LVM is given by hand.
		sc := newStorageContext(e)
		sc.lvm = true
		r := &pb.GetStorageLayoutResponse{LvmInstalled: true}
		collectLvm(context.Background(), e, sc, r)
		require.True(t, r.LvmKnown, strings.Join(r.Warnings, ";"))
		var vg *pb.LvmVg
		for _, v := range r.Vgs {
			if v.Name == "pictltest" {
				vg = v
			}
		}
		require.NotNil(t, vg)
		assert.EqualValues(t, 1, vg.PvCount)
		assert.EqualValues(t, 0, vg.LvCount)
		assert.Greater(t, vg.SizeBytes, int64(8<<20))
		found := false
		for _, p := range r.Pvs {
			found = found || (p.Name == dev2 && p.Vg == "pictltest")
		}
		assert.True(t, found, "the physical volume is listed with its group")
	}
}
