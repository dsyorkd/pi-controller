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
)

// Real systemd, gated: PI_UNIT_REAL=1 inside a privileged container that runs systemd as its init (see
// /mnt/project-files/fleet-architecture/real-install-unit-run.sh). It shows the point of the change: an agent that is
// killed in the middle of an install leaves the installer running to its end.

func realUnits(dir string) installUnits {
	return installUnits{dir: dir, available: systemdRunAvailable}
}

// TestRealInstallerHelper plays the agent: it starts an install and waits for it. The test below kills it.
func TestRealInstallerHelper(t *testing.T) {
	if os.Getenv("PI_UNIT_HELPER") != "1" {
		t.Skip("run by TestRealAnInstallerSurvivesTheAgentBeingKilled")
	}
	_, err := realUnits(os.Getenv("PI_UNIT_DIR")).run(context.Background(), execRunner{}, "k3s", []string{"K3S_TOKEN=tok en\"1"}, []string{os.Getenv("PI_UNIT_SCRIPT")})
	t.Logf("helper finished: %v", err)
}

func TestRealAnInstallerSurvivesTheAgentBeingKilled(t *testing.T) {
	if os.Getenv("PI_UNIT_REAL") != "1" {
		t.Skip("set PI_UNIT_REAL=1 in a container with systemd to run this")
	}
	require.True(t, systemdRunAvailable(), "systemd is not running here")
	dir := t.TempDir()
	out := filepath.Join(dir, "result")
	script := filepath.Join(dir, "slow.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho started\nsleep 5\necho \"token=$K3S_TOKEN\" > "+out+"\necho finished\n"), 0o700))
	stateDir := filepath.Join(dir, "installs")

	// The "agent": a separate process, so it can be killed the way an out-of-memory kill does it.
	agent := exec.Command(os.Args[0], "-test.run=^TestRealInstallerHelper$", "-test.v")
	agent.Env = append(os.Environ(), "PI_UNIT_HELPER=1", "PI_UNIT_DIR="+stateDir, "PI_UNIT_SCRIPT="+script)
	require.NoError(t, agent.Start())
	t.Cleanup(func() { _ = exec.Command("systemctl", "stop", "pi-install-k3s.service").Run() })

	require.Eventually(t, func() bool { return installUnitActive(context.Background(), execRunner{}, "k3s") }, 15*time.Second, 200*time.Millisecond, "the installer's unit started")
	require.NoError(t, agent.Process.Kill())
	_ = agent.Wait()

	assert.True(t, installUnitActive(context.Background(), execRunner{}, "k3s"), "the install is still running after the agent was killed")
	_, err := os.Stat(out)
	assert.True(t, os.IsNotExist(err), "and it has not finished yet")

	// A new agent starts: it notices the running install, counts it, and cleans up after it.
	before := installersRunning()
	adoptInstallers(realUnits(stateDir), execRunner{}, nil, 300*time.Millisecond)
	assert.Equal(t, before+1, installersRunning())
	_, err = os.ReadFile(filepath.Join(stateDir, "pi-install-k3s.env"))
	assert.NoError(t, err, "the environment file stays while the installer needs it")

	require.Eventually(t, func() bool { _, e := os.Stat(out); return e == nil }, 20*time.Second, 200*time.Millisecond, "the installer ran to its end")
	b, _ := os.ReadFile(out)
	assert.Equal(t, "token=tok en\"1\n", strings.TrimSuffix(string(b), "")+"", "the token reached the installer through the environment file, quotes intact")
	require.Eventually(t, func() bool { return installersRunning() == before }, 10*time.Second, 200*time.Millisecond)
	left, _ := os.ReadDir(stateDir)
	assert.Empty(t, left, "nothing with the token in it is left on disk")
}

// TestRealPrivateTmpHelper plays an agent that runs in its own unit with PrivateTmp=yes, as the one `pi install-server`
// and the join script install does: it writes the installer's script where scriptDir says and starts the install.
func TestRealPrivateTmpHelper(t *testing.T) {
	if os.Getenv("PI_UNIT_PTMP_HELPER") != "1" {
		t.Skip("run by TestRealAnInstallerCanReadItsScriptFromAnAgentWithAPrivateTmp")
	}
	u := realUnits(os.Getenv("PI_UNIT_DIR"))
	dir, err := u.scriptDir(os.TempDir())
	require.NoError(t, err)
	f, err := os.CreateTemp(dir, "k3s-install-*.sh")
	require.NoError(t, err)
	_, err = f.WriteString("#!/bin/sh\necho ran > " + os.Getenv("PI_UNIT_OUT") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	out, err := u.run(context.Background(), execRunner{}, "k3s", nil, []string{f.Name()})
	require.NoError(t, err, string(out))
}

func TestRealAnInstallerCanReadItsScriptFromAnAgentWithAPrivateTmp(t *testing.T) {
	if os.Getenv("PI_UNIT_REAL") != "1" {
		t.Skip("set PI_UNIT_REAL=1 in a container with systemd to run this")
	}
	require.True(t, systemdRunAvailable(), "systemd is not running here")
	// Outside /tmp: the point is what the agent's private /tmp hides, so nothing here may live under it.
	dir, err := os.MkdirTemp("/var/lib", "pi-private-tmp-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	out := filepath.Join(dir, "result")
	// The unit's /tmp is private too, so the test binary (which CI builds under /tmp) is copied to where it can run.
	bin := filepath.Join(dir, "agent.test")
	src, err := os.ReadFile(os.Args[0])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bin, src, 0o755))
	res, err := exec.Command("systemd-run", "--unit", "pi-private-tmp-agent", "--quiet", "--collect", "--wait", "--pipe",
		"--property", "PrivateTmp=yes",
		"--setenv", "PI_UNIT_PTMP_HELPER=1", "--setenv", "PI_UNIT_DIR="+filepath.Join(dir, "installs"), "--setenv", "PI_UNIT_OUT="+out,
		bin, "-test.run=^TestRealPrivateTmpHelper$", "-test.v").CombinedOutput()
	require.NoError(t, err, string(res))
	b, err := os.ReadFile(out)
	require.NoError(t, err, "the installer ran its script")
	assert.Equal(t, "ran\n", string(b))
}
