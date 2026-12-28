package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func swapReq(action string, mb int32) *pb.SystemChange {
	return &pb.SystemChange{Kind: "swap", SwapAction: action, SwapMb: mb}
}

const swapHdr = "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"

// swapNode is a node whose swap tools act on its /proc/swaps file and its folders.
func swapNode(t *testing.T, fstype string, freeBytes int64) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{"fallocate", "mkswap", "swapon", "swapoff"}, nil)
	e.statfs = func(string) (int64, int64, int64, error) { return freeBytes * 2, freeBytes, freeBytes, nil }
	writeFile(t, e.fs.root, "proc/self/mounts", "/dev/mmcblk0p2 / "+fstype+" rw 0 0\n")
	writeFile(t, e.fs.root, "proc/swaps", swapHdr)
	writeFile(t, e.fs.root, "proc/meminfo", "MemTotal:        1048576 kB\nMemAvailable:     800000 kB\n")
	writeFile(t, e.fs.root, "etc/fstab", "/dev/mmcblk0p2 / ext4 defaults 0 1\n")
	var mu sync.Mutex
	var log []string
	swaps := func() []string {
		b, _ := os.ReadFile(filepath.Join(e.fs.root, "proc/swaps"))
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, name+" "+strings.Join(args, " "))
		root := func(p string) string { return filepath.Join(e.fs.root, p) }
		switch name {
		case "mkdir":
			return nil, os.MkdirAll(root(args[len(args)-1]), 0o755)
		case "fallocate":
			return nil, os.WriteFile(root(args[2]), []byte("swapdata"), 0o644)
		case "chmod", "mkswap":
			return nil, nil
		case "rm":
			_ = os.Remove(root(args[len(args)-1]))
			return nil, nil
		case "swapon":
			if _, err := os.Stat(root(args[0])); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(root("proc/swaps"), []byte(strings.Join(append(swaps(), args[0]+"\t\tfile\t\t65536\t\t0\t\t-2"), "\n")+"\n"), 0o644)
		case "swapoff":
			var keep []string
			found := false
			for _, l := range swaps() {
				if strings.HasPrefix(l, args[0]+"\t") {
					found = true
					continue
				}
				keep = append(keep, l)
			}
			if !found {
				return nil, os.ErrInvalid
			}
			return nil, os.WriteFile(root("proc/swaps"), []byte(strings.Join(keep, "\n")+"\n"), 0o644)
		}
		return nil, os.ErrNotExist
	}
	return e, &log
}

func TestTheViewListsSwapAndSaysWhatCanBeChanged(t *testing.T) {
	e, _ := swapNode(t, "ext4", 4<<30)
	writeFile(t, e.fs.root, "proc/swaps", swapHdr+"/dev/zram0\t\tpartition\t524284\t\t1024\t\t100\n"+swapFile+"\t\tfile\t\t65536\t\t0\t\t-2\n")
	writeFile(t, e.fs.root, "etc/fstab", "/dev/mmcblk0p2 / ext4 defaults 0 1\n/swapfile none swap sw 0 0\n"+swapFile+" none swap sw 0 0 # pi-controller\n")
	writeFile(t, e.fs.root, "etc/systemd/zram-generator.conf", "[zram0]\n")
	r := collectSwap(context.Background(), e)
	assert.True(t, r.CanChange)
	require.Len(t, r.Devices, 2)
	assert.True(t, r.Devices[0].Zram)
	assert.True(t, r.Devices[1].Ours)
	assert.EqualValues(t, 524284, r.Devices[0].SizeKb)
	require.Len(t, r.Saved, 2)
	assert.False(t, r.Saved[0].Ours)
	assert.True(t, r.Saved[1].Ours)
	assert.Equal(t, "/etc/systemd/zram-generator.conf", r.ZramConfig)
	assert.Equal(t, "ext4", r.FsType)
}

func TestASwapFileIsMadeSwitchedOnSavedAndPutBackUnlessConfirmed(t *testing.T) {
	e, log := swapNode(t, "ext4", 4<<30)
	req := swapReq("create_file", 256)
	p, err := swapChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.NotEmpty(t, p.Warnings)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Contains(t, mustRead(t, e, "etc/fstab"), swapFile+" none swap sw 0 0 # pi-controller\n")
	assert.Contains(t, strings.Join(*log, "\n"), "fallocate -l 256M "+swapFile)
	require.NoError(t, swapChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "/dev/mmcblk0p2 / ext4 defaults 0 1\n", mustRead(t, e, "etc/fstab"))
	_, err = os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(swapFile, "/")))
	assert.True(t, os.IsNotExist(err), "the file is gone")
	assert.False(t, swapActive(e))
}

func TestTheSwapFileOfOursIsTakenAwayAndNothingElseIs(t *testing.T) {
	e, _ := swapNode(t, "ext4", 4<<30)
	_, err := newChanges(t).apply(context.Background(), e, swapReq("create_file", 128), 1)
	require.NoError(t, err)
	// The person's own swap line stays, and a second file is refused until this one is gone.
	p, err := swapChange{}.plan(context.Background(), e, swapReq("create_file", 128))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "already exists")
	req := swapReq("remove_file", 0)
	_, err = newChanges(t).apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.False(t, swapActive(e))
	assert.NotContains(t, mustRead(t, e, "etc/fstab"), "pi-controller")
	require.NoError(t, swapChange{}.verify(context.Background(), e, req))
	p, err = swapChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "has not made")
}

func TestSwapThatIsInUseIsNotSwitchedOffWithoutRoomInMemory(t *testing.T) {
	e, _ := swapNode(t, "ext4", 4<<30)
	_, err := newChanges(t).apply(context.Background(), e, swapReq("create_file", 128), 1)
	require.NoError(t, err)
	writeFile(t, e.fs.root, "proc/swaps", swapHdr+swapFile+"\t\tfile\t\t131072\t\t90000\t\t-2\n")
	writeFile(t, e.fs.root, "proc/meminfo", "MemTotal:  1048576 kB\nMemAvailable:  50000 kB\n")
	p, err := swapChange{}.plan(context.Background(), e, swapReq("remove_file", 0))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "run the node out of memory")
}

func TestRefusedSwapFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		fstype string
		free   int64
		mb     int32
		want   string
	}{
		"btrfs":        {"btrfs", 4 << 30, 128, "not one swap files"},
		"tmpfs":        {"tmpfs", 4 << 30, 128, "not one swap files"},
		"too big":      {"ext4", 100 << 20, 128, "more than half"},
		"half exactly": {"ext4", 256 << 20, 129, "more than half"},
	} {
		e, _ := swapNode(t, tc.fstype, tc.free)
		p, err := swapChange{}.plan(context.Background(), e, swapReq("create_file", tc.mb))
		require.NoError(t, err, name)
		assert.Contains(t, p.Refused, tc.want, name)
		_, err = newChanges(t).apply(context.Background(), e, swapReq("create_file", tc.mb), 1)
		assert.Error(t, err, name)
	}
	e, _ := swapNode(t, "ext4", 4<<30)
	writeFile(t, e.fs.root, "proc/cmdline", "root=/dev/nfs nfsroot=10.0.0.1:/x\n")
	p, err := swapChange{}.plan(context.Background(), e, swapReq("create_file", 128))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "boots from the network")
	e, _ = swapNode(t, "ext4", 4<<30)
	e.has = func(b string) bool { return b != "mkswap" }
	p, err = swapChange{}.plan(context.Background(), e, swapReq("create_file", 128))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not installed")
}

func TestOddSwapRequestsAreRefused(t *testing.T) {
	e, _ := swapNode(t, "ext4", 4<<30)
	for name, c := range map[string]*pb.SystemChange{
		"no action": swapReq("", 128), "too small": swapReq("create_file", 10), "too large": swapReq("create_file", 99999), "negative": swapReq("create_file", -5), "unknown": swapReq("resize", 128),
	} {
		_, err := swapChange{}.plan(context.Background(), e, c)
		assert.Error(t, err, name)
	}
}

func TestAnUndoOfSwapOnOrOffThatHasNothingToDoIsSkipped(t *testing.T) {
	e, _ := swapNode(t, "ext4", 4<<30)
	assert.True(t, swapUndoSkippable(e, []string{"swapoff", swapFile}), "not on: nothing to switch off")
	assert.False(t, swapUndoSkippable(e, []string{"swapon", swapFile}))
	writeFile(t, e.fs.root, "proc/swaps", swapHdr+swapFile+"\t\tfile\t\t1\t\t0\t\t-2\n")
	assert.False(t, swapUndoSkippable(e, []string{"swapoff", swapFile}))
	assert.True(t, swapUndoSkippable(e, []string{"swapon", swapFile}), "already on")
	assert.False(t, swapUndoSkippable(e, []string{"rm", "-f", swapFile}))
}

func TestAnUnconfirmedRemovalPutsTheSwapFileTheLineAndTheSwapBack(t *testing.T) {
	e, log := swapNode(t, "ext4", 4<<30)
	// The first change is confirmed: left alone it would be rolled back on its own timer at about the same moment
	// as the removal below, and the two rollbacks would undo each other's work.
	first := newChanges(t)
	created, err := first.apply(context.Background(), e, swapReq("create_file", 128), 1)
	require.NoError(t, err)
	_, err = first.confirm(e, created.ChangeId)
	require.NoError(t, err)
	fstabWith := mustRead(t, e, "etc/fstab")
	before, err := os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(swapFile, "/")))
	require.NoError(t, err)

	c := newChanges(t)
	st, err := c.apply(context.Background(), e, swapReq("remove_file", 0), 1)
	require.NoError(t, err)
	assert.False(t, swapActive(e))
	_, err = os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(swapFile, "/")))
	require.True(t, os.IsNotExist(err), "the file is deleted while the change waits")

	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.True(t, swapActive(e), "swapped on again")
	assert.Equal(t, fstabWith, mustRead(t, e, "etc/fstab"), "the line is back")
	after, err := os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(swapFile, "/")))
	require.NoError(t, err, "the file is back")
	assert.Equal(t, before.Size(), after.Size(), "of the same size")
	all := strings.Join(*log, "\n")
	assert.Contains(t, all, "fallocate -l")
	assert.Less(t, strings.LastIndex(all, "mkswap "), strings.LastIndex(all, "swapon "), "made into swap before it is switched on")
}
