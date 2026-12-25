package agent

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func TestProcessStatesUseWhatGopsutilReports(t *testing.T) {
	cases := map[string]procState{
		"running": stateRunning, "R": stateRunning,
		"sleep": stateSleeping, "disk-sleep": stateSleeping, "idle": stateSleeping, "S": stateSleeping,
		"stop": stateStopped, "T": stateStopped,
		"zombie": stateZombie, "Z": stateZombie,
		"lock": stateOther, "": stateOther,
	}
	for in, want := range cases {
		assert.Equal(t, want, processState(in), in)
	}
}

func TestCPUBreakdownCoversOnlyTheIntervalBetweenTwoReadings(t *testing.T) {
	// A machine that was idle for a day and busy for the last second must not
	// look idle: the share is of the difference, not of the time since boot.
	a := cpu.TimesStat{User: 100, Idle: 86400}
	b := cpu.TimesStat{User: 100.75, System: 0.25, Idle: 86400}
	user, system, idle, iowait := cpuBreakdown(a, b)
	assert.InDelta(t, 75, user, 0.01)
	assert.InDelta(t, 25, system, 0.01)
	assert.InDelta(t, 0, idle, 0.01)
	assert.InDelta(t, 0, iowait, 0.01)

	u, s, i, w := cpuBreakdown(a, a)
	assert.Zero(t, u+s+i+w, "no time passed, nothing to report")
}

func TestSystemInfoAndHealthAreMeasured(t *testing.T) {
	svc, err := NewGPIOService(logger.Default())
	require.NoError(t, err)
	info, err := svc.GetSystemInfo(context.Background(), &pb.GetSystemInfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, runtime.GOARCH, info.Architecture)
	assert.EqualValues(t, runtime.NumCPU(), info.CpuCores)
	assert.NotEmpty(t, info.Hostname)
	assert.NotEqual(t, "pi-agent", info.Hostname, "not the placeholder")
	assert.Positive(t, info.MemoryTotal)

	svc.started = svc.started.Add(-90 * time.Second) // pretend it has been up for a while
	health, err := svc.AgentHealth(context.Background(), &pb.AgentHealthRequest{})
	require.NoError(t, err)
	assert.Equal(t, "1m30s", health.Uptime)
	assert.NotEqual(t, "1.0.0", health.Version)
}
