package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func unitsIn(t *testing.T) installUnits {
	return installUnits{dir: filepath.Join(t.TempDir(), "installs"), available: func() bool { return true }}
}

// systemdFake answers the way systemctl and systemd-run do: no unit is active unless active says so.
func systemdFake(active *atomic.Bool, hook func(c runCall) ([]byte, error)) *fakeRunner {
	return &fakeRunner{hook: func(c runCall) ([]byte, error) {
		if c.name == "systemctl" && len(c.args) > 0 && c.args[0] == "list-units" {
			if active.Load() {
				return []byte("pi-install-k3s.service loaded active running pi-controller installer: k3s\n"), nil
			}
			return nil, nil
		}
		if hook != nil {
			return hook(c)
		}
		return nil, nil
	}}
}

func TestAnInstallerRunsInItsOwnUnitWithItsSecretsInAFileOnlyRootCanRead(t *testing.T) {
	u := unitsIn(t)
	var active atomic.Bool
	var envSeen, modeSeen string
	r := systemdFake(&active, func(c runCall) ([]byte, error) {
		if c.name == "systemd-run" {
			for _, a := range c.args {
				if p, ok := strings.CutPrefix(a, "EnvironmentFile="); ok {
					b, err := os.ReadFile(p)
					require.NoError(t, err)
					envSeen = string(b)
					st, _ := os.Stat(p)
					modeSeen = st.Mode().Perm().String()
				}
			}
		}
		return []byte("installed\n"), nil
	})
	out, err := u.run(context.Background(), r, "k3s", []string{"K3S_TOKEN=s3cr3t \"quoted\"", "K3S_URL=https://10.0.0.2:6443"}, []string{"/tmp/install.sh", "server"})
	require.NoError(t, err)
	assert.Contains(t, string(out), "installed")

	var run *runCall
	for i := range r.calls {
		if r.calls[i].name == "systemd-run" {
			run = &r.calls[i]
		}
	}
	require.NotNil(t, run)
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "--unit pi-install-k3s")
	assert.Contains(t, joined, "--wait")
	assert.Contains(t, joined, "--collect")
	assert.Contains(t, joined, "-- /bin/sh /tmp/install.sh server")
	assert.NotContains(t, joined, "s3cr3t", "the token is never on a command line")
	assert.Contains(t, envSeen, `K3S_TOKEN="s3cr3t \"quoted\""`)
	assert.Contains(t, envSeen, `K3S_URL="https://10.0.0.2:6443"`)
	assert.Equal(t, "-rw-------", modeSeen)
	left, _ := os.ReadDir(u.dir)
	assert.Empty(t, left, "the environment file and the log are removed afterwards")
}

func TestWithoutSystemdTheInstallerRunsAsBefore(t *testing.T) {
	r := &fakeRunner{}
	_, err := installUnits{}.run(context.Background(), r, "docker", []string{"X=1"}, []string{"/tmp/d.sh"})
	require.NoError(t, err)
	require.Len(t, r.calls, 1)
	assert.Equal(t, "sh", r.calls[0].name)
	assert.Equal(t, []string{"/tmp/d.sh"}, r.calls[0].args)
	assert.Equal(t, []string{"X=1"}, r.calls[0].env)
}

func TestASecondInstallOfTheSameThingIsRefusedAndTouchesNothing(t *testing.T) {
	u := unitsIn(t)
	require.NoError(t, os.MkdirAll(u.dir, 0o700))
	mine := filepath.Join(u.dir, "pi-install-k3s.env")
	require.NoError(t, os.WriteFile(mine, []byte("K3S_TOKEN=\"keep\"\n"), 0o600))
	var active atomic.Bool
	active.Store(true)
	r := systemdFake(&active, nil)
	_, err := u.run(context.Background(), r, "k3s", nil, []string{"/tmp/x.sh"})
	require.ErrorIs(t, err, errInstallRunning)
	b, rerr := os.ReadFile(mine)
	require.NoError(t, rerr)
	assert.Equal(t, "K3S_TOKEN=\"keep\"\n", string(b), "the running install's own files are left alone")
	for _, c := range r.calls {
		assert.NotEqual(t, "systemd-run", c.name)
	}
}

func TestAnInstallThatRunsOutOfTimeAsksItsUnitToStop(t *testing.T) {
	u := unitsIn(t)
	var active atomic.Bool
	r := systemdFake(&active, func(c runCall) ([]byte, error) {
		if c.name == "systemd-run" {
			time.Sleep(60 * time.Millisecond)
			return nil, errors.New("signal: terminated")
		}
		return nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := u.run(ctx, r, "docker", nil, []string{"/tmp/x.sh"})
	require.Error(t, err)
	var stopped bool
	for _, c := range r.calls {
		if c.name == "systemctl" && len(c.args) == 2 && c.args[0] == "stop" && c.args[1] == "pi-install-docker.service" {
			stopped = true
		}
	}
	assert.True(t, stopped, "the unit is stopped, not left running past its time")
}

func TestEnvironmentEntriesCannotStartAnotherEntry(t *testing.T) {
	_, err := envFileLine("K3S_TOKEN=abc\nINJECTED=1")
	assert.Error(t, err)
	_, err = envFileLine("BAD KEY=1")
	assert.Error(t, err)
	line, err := envFileLine(`A=back\slash "q"`)
	require.NoError(t, err)
	assert.Equal(t, "A=\"back\\\\slash \\\"q\\\"\"\n", line)
}

func TestAnInstallerThatOutlivedTheAgentIsWaitedForAndItsFilesCleanedUp(t *testing.T) {
	u := unitsIn(t)
	require.NoError(t, os.MkdirAll(u.dir, 0o700))
	for _, f := range []string{"pi-install-k3s.env", "pi-install-k3s.log", "pi-install-docker.env"} {
		require.NoError(t, os.WriteFile(filepath.Join(u.dir, f), []byte("x"), 0o600))
	}
	var active atomic.Bool
	active.Store(true)
	r := systemdFake(&active, nil)
	var said string
	before := installersRunning()
	adoptInstallers(u, r, func(m string) { said = m }, 5*time.Millisecond)

	assert.Contains(t, said, "k3s")
	assert.Equal(t, before+1, installersRunning(), "it counts as running, so the agent waits for it and a second one is refused")
	_, err := os.Stat(filepath.Join(u.dir, "pi-install-docker.env"))
	assert.True(t, os.IsNotExist(err), "files of an installer that is no longer running are removed at once")
	_, err = os.Stat(filepath.Join(u.dir, "pi-install-k3s.env"))
	assert.NoError(t, err, "the running one's files stay")

	active.Store(false)
	require.Eventually(t, func() bool { return installersRunning() == before }, 2*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		_, e1 := os.Stat(filepath.Join(u.dir, "pi-install-k3s.env"))
		_, e2 := os.Stat(filepath.Join(u.dir, "pi-install-k3s.log"))
		return os.IsNotExist(e1) && os.IsNotExist(e2)
	}, 2*time.Second, 5*time.Millisecond)
}

func TestUninstallWaitsForAnInstallThatOutlivedTheAgent(t *testing.T) {
	var active atomic.Bool
	active.Store(true)
	r := systemdFake(&active, nil)
	m, p := newTestK3s(t, r)
	m.units = installUnits{dir: t.TempDir(), available: func() bool { return true }}
	touch(t, p.Binary, "")
	touch(t, p.ServerUnit, "")

	before := installersRunning()
	err := m.Uninstall()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still running")
	for _, c := range r.calls {
		assert.NotEqual(t, "sh", c.name, "the uninstall script is not started")
	}
	assert.Equal(t, before, installersRunning(), "a refused uninstall leaves no installer counted")

	active.Store(false)
	require.NoError(t, m.Uninstall(), "once the install is over the uninstall goes ahead")
	m.Wait()
}

func TestScriptDirIsTheStateDirOnlyWithSystemd(t *testing.T) {
	u := unitsIn(t)
	dir, err := u.scriptDir("/fallback")
	require.NoError(t, err)
	assert.Equal(t, u.dir, dir, "the unit cannot see the agent's private /tmp, so the script goes where both can see it")
	st, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), st.Mode().Perm())

	dir, err = installUnits{}.scriptDir("/fallback")
	require.NoError(t, err)
	assert.Equal(t, "/fallback", dir, "without systemd the installer is the agent's child and shares its /tmp")
}
