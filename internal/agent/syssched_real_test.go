package agent

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real systemd and journald, gated: PI_JOBS_REAL=1 inside a privileged container that runs systemd as its init (see
// /mnt/project-files/fleet-architecture/real-install-unit-run.sh). It lists a timer made here and reads a message
// this test wrote to the journal.
func TestRealJobsAndLogsWithSystemd(t *testing.T) {
	if os.Getenv("PI_JOBS_REAL") != "1" {
		t.Skip("set PI_JOBS_REAL=1 in a container with systemd to run this")
	}
	require.True(t, systemdRunAvailable(), "systemd is not running here")
	require.NoError(t, os.WriteFile("/etc/systemd/system/pictl-real.service", []byte("[Service]\nType=oneshot\nExecStart=/bin/true\n"), 0o644))
	require.NoError(t, os.WriteFile("/etc/systemd/system/pictl-real.timer", []byte("[Unit]\nDescription=Real timer\n[Timer]\nOnCalendar=daily\n[Install]\nWantedBy=timers.target\n"), 0o644))
	require.NoError(t, os.WriteFile("/etc/cron.d/pictl-real", []byte("*/5 * * * * root /usr/local/bin/real-job --now\n"), 0o644))
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "disable", "--now", "pictl-real.timer").Run()
		_ = os.Remove("/etc/systemd/system/pictl-real.timer")
		_ = os.Remove("/etc/systemd/system/pictl-real.service")
		_ = os.Remove("/etc/cron.d/pictl-real")
	})
	require.NoError(t, exec.Command("systemctl", "daemon-reload").Run())
	require.NoError(t, exec.Command("systemctl", "enable", "--now", "pictl-real.timer").Run())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs := collectJobs(ctx, realSysEnv())
	t.Logf("jobs: %+v", jobs)
	var found *pb.JobTimer
	for _, tm := range jobs.Timers {
		if tm.Unit == "pictl-real.timer" {
			found = tm
		}
	}
	require.NotNil(t, found, "the timer is listed; warnings: %v", jobs.Warnings)
	assert.Equal(t, "pictl-real.service", found.Activates)
	assert.Equal(t, "enabled", found.Enabled)
	assert.Positive(t, found.NextUnix, "the next run is a real time")
	assert.Equal(t, "Real timer", found.Description)
	cron := false
	for _, c := range jobs.Cron {
		if c.File == "/etc/cron.d/pictl-real" {
			cron = true
			assert.Equal(t, "root", c.User)
			assert.Equal(t, "*/5 * * * *", c.Schedule)
		}
	}
	assert.True(t, cron, "the cron line is listed")

	// Many entries, not one: journald decides an entry's unit from the sender's cgroup when it receives it, and a short
	// lived sender can be looked up differently from one entry to the next. Whatever it decides, the source shown is the
	// program's own tag, because the scope a container's shell runs in is not a name worth showing.
	const writes = 20
	for i := 0; i < writes; i++ {
		require.NoError(t, exec.Command("logger", "-t", "pictl-real", "hello from the jobs test").Run())
	}
	time.Sleep(time.Second)
	logs, err := collectLogs(ctx, realSysEnv(), &pb.GetLogsRequest{Since: "15m", Text: "hello from the jobs test", Priority: -1})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(logs.Entries), writes, "the journal has every message")
	for i, en := range logs.Entries {
		assert.Equal(t, "pictl-real", en.Source, "entry %d", i)
		assert.Positive(t, en.TimeMs)
	}
}
