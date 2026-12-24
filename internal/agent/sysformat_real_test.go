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

// TestRealFormatOnALoopDevice formats a loop device that the test makes itself, with the real lsblk, wipefs and
// mkfs. It never touches anything else: the device must be one that losetup just handed out for the test's
// own image file, and the test stops before doing anything if it is not. Run it as root with PI_FORMAT_REAL=1.
func TestRealFormatOnALoopDevice(t *testing.T) {
	if os.Getenv("PI_FORMAT_REAL") != "1" {
		t.Skip("set PI_FORMAT_REAL=1 (as root, with losetup, lsblk, wipefs and mkfs.ext4) to run against a real loop device")
	}
	for _, b := range []string{"losetup", "lsblk", "wipefs", "mkfs.ext4", "mount", "umount"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip(b + " is not installed")
		}
	}
	img := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(img, nil, 0o600))
	require.NoError(t, os.Truncate(img, 64<<20))
	out, err := exec.Command("losetup", "-f", "--show", img).Output()
	if err != nil {
		t.Skip("no loop device could be made here: " + err.Error())
	}
	dev := strings.TrimSpace(string(out))
	require.Regexp(t, `^/dev/loop[0-9]+$`, dev)
	t.Cleanup(func() { _ = exec.Command("umount", dev).Run(); _ = exec.Command("losetup", "-d", dev).Run() })
	// The device really is backed by the file that was just made, and nothing else.
	back, err := exec.Command("losetup", "-nO", "BACK-FILE", dev).Output()
	require.NoError(t, err)
	require.Equal(t, img, strings.TrimSpace(string(back)), "this is not the loop device the test made; stopping")

	formatAllowLoop = true
	t.Cleanup(func() { formatAllowLoop = false })
	e := realSysEnv()
	ctx := context.Background()

	// Something old on it: a filesystem with a file.
	require.NoError(t, exec.Command("mkfs.ext4", "-q", "-L", "old", dev).Run())
	mnt := t.TempDir()
	require.NoError(t, exec.Command("mount", dev, mnt).Run())
	require.NoError(t, os.WriteFile(filepath.Join(mnt, "keep.txt"), []byte("precious"), 0o600))

	req := &pb.FormatRequest{Device: dev, Fstype: "ext4", Label: "fresh"}
	p, err := planFormat(ctx, e, req)
	require.NoError(t, err)
	t.Logf("plan while mounted: refusals=%v contents=%v", p.Refusals, p.Contents)
	assert.Contains(t, strings.Join(p.Refusals, "\n"), "is in use at", "a mounted disk is refused")
	confirm := &pb.FormatRequest{Device: dev, Fstype: "ext4", Label: "fresh", ConfirmName: p.Name, Serial: p.Serial, PlanDigest: p.Digest}
	_, err = applyFormat(ctx, e, confirm)
	require.Error(t, err)
	b, err := os.ReadFile(filepath.Join(mnt, "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "precious", string(b), "the refused format left the file alone")

	require.NoError(t, exec.Command("umount", dev).Run())
	p, err = planFormat(ctx, e, req)
	require.NoError(t, err)
	t.Logf("plan unmounted: refusals=%v contents=%v identity=%q", p.Refusals, p.Contents, p.IdentityNote)
	require.Empty(t, p.Refusals)
	assert.Contains(t, strings.Join(p.Contents, " "), "ext4")
	confirm = &pb.FormatRequest{Device: dev, Fstype: "ext4", Label: "fresh", ConfirmName: p.Name, Serial: p.Serial, PlanDigest: p.Digest}
	res, err := applyFormat(ctx, e, confirm)
	require.NoError(t, err, "%v", res)
	t.Logf("steps: %v uuid=%s", res.Steps, res.Uuid)

	require.NoError(t, exec.Command("mount", dev, mnt).Run())
	_, statErr := os.Stat(filepath.Join(mnt, "keep.txt"))
	assert.True(t, os.IsNotExist(statErr), "the old file is gone")
	require.NoError(t, exec.Command("umount", dev).Run())
	lb, err := exec.Command("blkid", "-p", "-o", "value", "-s", "TYPE", dev).Output()
	require.NoError(t, err)
	assert.Equal(t, "ext4", strings.TrimSpace(string(lb)))
	ll, err := exec.Command("blkid", "-p", "-o", "value", "-s", "LABEL", dev).Output()
	require.NoError(t, err)
	assert.Equal(t, "fresh", strings.TrimSpace(string(ll)))
}
