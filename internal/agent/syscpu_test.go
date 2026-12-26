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

	pb "github.com/dsyorkd/pi-controller/proto"
)

func cpuReq(g string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "cpu", CpuAction: "set_governor", CpuGovernor: g}
}

// cpuNode fakes four CPUs with the same available governors.
func cpuNode(t *testing.T, govs ...string) sysEnv {
	t.Helper()
	e := fakeEnv(t, nil, nil)
	for i, g := range govs {
		d := "sys/devices/system/cpu/cpu" + string(rune('0'+i)) + "/cpufreq/"
		writeFile(t, e.fs.root, d+"scaling_governor", g+"\n")
		writeFile(t, e.fs.root, d+"scaling_available_governors", "conservative ondemand userspace powersave performance schedutil\n")
	}
	return e
}

func cpuGov(e sysEnv, i int) string {
	return readTrimmed(filepath.Join(e.fs.root, "sys/devices/system/cpu/cpu"+string(rune('0'+i))+"/cpufreq/scaling_governor"))
}

func TestRefusedCPUGovernorChanges(t *testing.T) {
	ctx := context.Background()
	e := cpuNode(t, "ondemand", "ondemand")
	for _, c := range []struct{ g, want string }{
		{"ondemand", "already ondemand"},
		{"userspace", "not offered"},
		{"turbo", "does not list"},
	} {
		p, err := cpuChange{}.plan(ctx, e, cpuReq(c.g))
		require.NoError(t, err)
		assert.Contains(t, p.Refused, c.want, c.g)
	}
	for _, bad := range []string{"", "-a", "../x", "a b", "x\ny", strings.Repeat("a", 40), "Perf"} {
		_, err := cpuChange{}.plan(ctx, e, cpuReq(bad))
		assert.Error(t, err, bad)
	}
	_, err := cpuChange{}.plan(ctx, e, &pb.SystemChange{Kind: "cpu", CpuAction: "other", CpuGovernor: "powersave"})
	assert.Error(t, err)
	none := fakeEnv(t, nil, nil)
	p, _ := cpuChange{}.plan(ctx, none, cpuReq("powersave"))
	assert.Contains(t, p.Refused, "no CPU frequency scaling")
	assert.Equal(t, "ondemand", cpuGov(e, 0), "planning writes nothing")

	// a governor that only some CPUs list is not offered
	mixed := cpuNode(t, "ondemand", "ondemand")
	writeFile(t, mixed.fs.root, "sys/devices/system/cpu/cpu1/cpufreq/scaling_available_governors", "ondemand powersave\n")
	p, _ = cpuChange{}.plan(ctx, mixed, cpuReq("performance"))
	assert.Contains(t, p.Refused, "does not list")
	p, _ = cpuChange{}.plan(ctx, mixed, cpuReq("powersave"))
	assert.Empty(t, p.Refused)
}

func TestPerformanceIsRefusedUnderVoltageAndWarnedAfterIt(t *testing.T) {
	ctx := context.Background()
	mk := func(throttled string) sysEnv {
		e := fakeEnv(t, []string{"vcgencmd"}, map[string]string{"vcgencmd get_throttled": "throttled=" + throttled + "\n"})
		writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 5 Model B\x00")
		writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_governor", "ondemand\n")
		writeFile(t, e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_available_governors", "ondemand performance powersave\n")
		return e
	}
	p, err := cpuChange{}.plan(ctx, mk("0x1"), cpuReq("performance"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "under-voltage right now")
	p, _ = cpuChange{}.plan(ctx, mk("0x10000"), cpuReq("performance"))
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "check its power supply")
	p, _ = cpuChange{}.plan(ctx, mk("0x0"), cpuReq("performance"))
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "hotter")
	p, _ = cpuChange{}.plan(ctx, mk("0x1"), cpuReq("powersave"))
	assert.Empty(t, p.Refused, "slowing down is fine under-voltage")
	assert.Contains(t, strings.Join(p.Warnings, " "), "runs slower")
}

func TestTheGovernorIsSetOnEveryCPUAndPutBackUnlessConfirmed(t *testing.T) {
	e := cpuNode(t, "ondemand", "ondemand", "schedutil", "ondemand")
	req := cpuReq("powersave")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	for i := 0; i < 4; i++ {
		assert.Equal(t, "powersave", cpuGov(e, i))
	}
	require.NoError(t, cpuChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{"ondemand", "ondemand", "schedutil", "ondemand"}, []string{cpuGov(e, 0), cpuGov(e, 1), cpuGov(e, 2), cpuGov(e, 3)}, "each CPU gets its own old governor back")
	assert.Error(t, cpuChange{}.verify(context.Background(), e, req))
}

func TestAChangeThatFailsHalfWayIsPutBackAndTheKernelFileIsNeverReplaced(t *testing.T) {
	e := cpuNode(t, "ondemand", "ondemand")
	// the second CPU's setting cannot be read or written (a directory stands in for it, which fails for root too)
	bad := filepath.Join(e.fs.root, "sys/devices/system/cpu/cpu1/cpufreq/scaling_governor")
	require.NoError(t, os.Remove(bad))
	require.NoError(t, os.Mkdir(bad, 0o755))
	_, err := newChanges(t).apply(context.Background(), e, cpuReq("powersave"), 60)
	require.Error(t, err)
	assert.Equal(t, "ondemand", cpuGov(e, 0), "the CPU that was changed is put back")
	fi, err := os.Lstat(filepath.Join(e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"))
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
	_, err = os.Stat(filepath.Join(e.fs.root, "sys/devices/system/cpu/cpu0/cpufreq/scaling_governor.pi-new"))
	assert.True(t, os.IsNotExist(err), "no temporary file is left in the kernel's folder")
}

func TestASysfsUndoWritesInPlaceAndNeverCreatesAFile(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "sys/x/setting", "new\n")
	rec := &changeRecord{ID: "t", Undo: []undoStep{
		{Op: "sysfs", Path: "/sys/x/setting", Content: []byte("old\n")},
		{Op: "sysfs", Path: "/sys/gone/setting", Content: []byte("old\n")}, // the setting went away: nothing to put back
	}}
	_, err := revert(context.Background(), e, rec)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, "sys/x/setting"))
	assert.Equal(t, "old\n", string(b))
	_, err = os.Stat(filepath.Join(e.fs.root, "sys/gone"))
	assert.True(t, os.IsNotExist(err), "never created")
	_, err = revert(context.Background(), e, rec)
	require.NoError(t, err, "safe to run twice")
}
