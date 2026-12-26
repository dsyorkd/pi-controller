package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// TestRealK3sInstallAndUninstall installs K3s through the agent's own code with
// the vendored install script, waits for the node to be Ready, checks the version
// is the one asked for, and removes it again. Gated: PI_K3S_REAL=1, as root, on a
// throw-away machine with systemd (see test/real/k3s.sh). It starts a real cluster.
func TestRealK3sInstallAndUninstall(t *testing.T) {
	if os.Getenv("PI_K3S_REAL") != "1" {
		t.Skip("set PI_K3S_REAL=1 on a throw-away machine to run this")
	}
	const want = "v1.34.13+k3s1" // not the newest release, so a script that ignored the request would show
	m := NewK3sManager(logger.Default())
	require.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, Version: want}))
	m.Wait()

	ctx := context.Background()
	st := m.Status(ctx, false)
	require.Equal(t, pb.K3SPhase_K3S_PHASE_INSTALLED, st.Phase, "install failed: %s", st.Message)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, st.Role)
	assert.Equal(t, want, st.Version)

	deadline := time.Now().Add(4 * time.Minute)
	ready := false
	var last string
	for time.Now().Before(deadline) {
		out, _ := exec.CommandContext(ctx, "/usr/local/bin/k3s", "kubectl", "get", "nodes", "--no-headers").CombinedOutput()
		last = string(out)
		if strings.Contains(last, " Ready") && strings.Contains(last, want) {
			ready = true
			break
		}
		time.Sleep(5 * time.Second)
	}
	if !assert.True(t, ready, "the node did not become Ready at %s; last answer: %s", want, last) {
		// Say why in the job log, since the runner is gone once the job ends.
		logs, _ := exec.CommandContext(ctx, "journalctl", "-u", "k3s", "--no-pager", "-n", "60").CombinedOutput()
		t.Logf("k3s journal:\n%s", logs)
	}

	require.NoError(t, m.Uninstall())
	m.Wait()
	after := m.Status(ctx, false)
	assert.Equal(t, pb.K3SPhase_K3S_PHASE_NOT_INSTALLED, after.Phase, after.Message)
	_, err := os.Stat("/usr/local/bin/k3s")
	assert.True(t, os.IsNotExist(err), "the K3s binary is still there after uninstall")
}
