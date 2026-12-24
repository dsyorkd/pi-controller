package agent

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// Stopping the agent waits for a running installer instead of leaving it to be
// killed with the process.
func TestStopWaitsForARunningInstaller(t *testing.T) {
	resetInstallers(t)
	assert.True(t, WaitForInstallers(time.Second), "nothing running: no wait")

	end, err := beginInstaller()
	require.NoError(t, err)
	assert.False(t, WaitForInstallers(300*time.Millisecond), "an installer is running")

	go func() {
		time.Sleep(200 * time.Millisecond)
		end()
		end() // ending twice is harmless
	}()
	start := time.Now()
	assert.True(t, WaitForInstallers(5*time.Second), "returns when the installer ends")
	assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
	assert.Zero(t, installersRunning())
}

func resetInstallers(t *testing.T) {
	t.Helper()
	reset := func() {
		installers.mu.Lock()
		installers.n, installers.stopping = 0, false
		installers.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// A K3s install is counted as soon as the request is accepted, before its
// goroutine runs, so a stop that starts right after cannot read zero.
func TestK3sInstallIsCountedBeforeItsGoroutineRuns(t *testing.T) {
	resetInstallers(t)
	runner := &fakeRunner{block: make(chan struct{})}
	m, _ := newTestK3s(t, runner)
	require.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
	assert.Equal(t, 1, installersRunning(), "counted when Install returns")

	s := &Server{logger: logger.Default()}
	drained := make(chan struct{})
	go func() { s.drainInstallers(); close(drained) }()
	select {
	case <-drained:
		t.Fatal("stopped while the installer was still running")
	case <-time.After(300 * time.Millisecond):
	}
	close(runner.block)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop after the installer ended")
	}
	assert.Zero(t, installersRunning())
}

// Once the agent is stopping, a request to install is refused with a clear
// message, not started and then cut off.
func TestInstallsAreRefusedOnceTheAgentIsStopping(t *testing.T) {
	resetInstallers(t)
	runner := &fakeRunner{}
	m, _ := newTestK3s(t, runner)
	(&Server{logger: logger.Default()}).drainInstallers()

	err := m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopping")
	assert.Empty(t, runner.calls, "nothing was run")
	assert.Zero(t, installersRunning())
	assert.Error(t, m.Uninstall())
}

// A package job that runs as a child of the agent (no systemd-run on the node)
// is an installer too: stopping the agent must wait for a half-finished dpkg.
func TestDirectPackageJobIsCountedAsAnInstaller(t *testing.T) {
	resetInstallers(t)
	release := make(chan struct{})
	j := newJobs(t, func(_ context.Context, _ []string, _ io.Writer) (int, error) {
		<-release
		return 0, nil
	})
	e := aptEnv(t)
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	assert.Equal(t, 1, installersRunning(), "a running direct job holds the stop")
	close(release)
	assert.Equal(t, jobSucceeded, waitState(t, j, e, id))
	require.Eventually(t, func() bool { return installersRunning() == 0 }, 5*time.Second, 20*time.Millisecond)

	refuseNewInstallers()
	_, err = j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, code(err))
}
