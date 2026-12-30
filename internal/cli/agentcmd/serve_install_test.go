package agentcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() { serverSettle = 0 }

func fakeServerSystem(t *testing.T, root string, ran *[]string) *system {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "pi")
	require.NoError(t, os.WriteFile(exe, []byte("BINARY"), 0o755))
	s := &system{
		run: func(name string, args ...string) error {
			*ran = append(*ran, name+" "+strings.Join(args, " "))
			return nil
		},
		root:    root,
		exePath: func() (string, error) { return exe, nil },
		stdout:  os.Stderr,
	}
	s.hasUnit = func() bool {
		_, err := os.Stat(s.path("/etc/systemd/system/" + serviceName))
		return err == nil
	}
	return s
}

func TestInstallServerRunsAsRootAndReplacesTheClientService(t *testing.T) {
	root := t.TempDir()
	// A machine that already runs the separate agent service.
	clientUnit := filepath.Join(root, "etc/systemd/system", serviceName)
	require.NoError(t, os.MkdirAll(filepath.Dir(clientUnit), 0o755))
	require.NoError(t, os.WriteFile(clientUnit, []byte("[Service]"), 0o644))

	var ran []string
	require.NoError(t, runInstallServer(fakeServerSystem(t, root, &ran)))

	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system", serverServiceName))
	require.NoError(t, err)
	assert.NotContains(t, string(unit), "User=", "the service must run as root")
	assert.Contains(t, string(unit), "--serve")
	// Stopping the service must not kill an installer in the middle of a package.
	assert.Contains(t, string(unit), "KillMode=mixed")
	assert.Contains(t, string(unit), "TimeoutStopSec=1800")
	assert.Contains(t, string(unit), "OOMScoreAdjust=-500", "the agent must outlive the apps it manages")
	assert.Contains(t, string(unit), "GOMEMLIMIT=")

	conf, err := os.ReadFile(filepath.Join(root, "etc/pi/pi.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(conf), "serve: true")

	assert.NoFileExists(t, clientUnit, "the separate agent unit would clash on the agent port")
	assert.Contains(t, ran, "systemctl disable --now "+serviceName)
	assert.Contains(t, ran, "systemctl restart "+serverServiceName)
	bin, err := os.ReadFile(filepath.Join(root, "usr/local/bin/pi"))
	require.NoError(t, err)
	assert.Equal(t, "BINARY", string(bin))
}

func TestInstallServerKeepsAnExistingConfig(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "etc/pi/pi.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(conf), 0o755))
	require.NoError(t, os.WriteFile(conf, []byte("role: control-plane\n# mine\n"), 0o600))

	var ran []string
	require.NoError(t, runInstallServer(fakeServerSystem(t, root, &ran)))

	got, err := os.ReadFile(conf)
	require.NoError(t, err)
	assert.Contains(t, string(got), "# mine")
	assert.NotContains(t, strings.Join(ran, ";"), "disable --now", "no client unit, nothing to stop")
}

func TestInstallServerCreatesTheDataDirEvenWithAnExistingConfig(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "etc/pi/pi.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(conf), 0o755))
	require.NoError(t, os.WriteFile(conf, []byte("role: control-plane\n"), 0o600))

	var ran []string
	require.NoError(t, runInstallServer(fakeServerSystem(t, root, &ran)))
	assert.DirExists(t, filepath.Join(root, "var/lib/pi"), "the unit's WorkingDirectory must exist")
}

func TestInstallServerFailsWhenTheServiceDoesNotStayUp(t *testing.T) {
	root := t.TempDir()
	var ran []string
	s := fakeServerSystem(t, root, &ran)
	s.run = func(name string, args ...string) error {
		ran = append(ran, name+" "+strings.Join(args, " "))
		if len(args) > 0 && args[0] == "is-active" {
			return os.ErrProcessDone // crash-looping
		}
		return nil
	}
	err := runInstallServer(s)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not stay up")
}

func TestInstallServerPointsAtTheFirstPasswordFileWithoutPrintingIt(t *testing.T) {
	root := t.TempDir()
	pw := filepath.Join(root, "var/lib/pi/initial-admin-password")
	require.NoError(t, os.MkdirAll(filepath.Dir(pw), 0o700))
	require.NoError(t, os.WriteFile(pw, []byte("hunter2-secret\n"), 0o600))

	var ran []string
	var out strings.Builder
	s := fakeServerSystem(t, root, &ran)
	s.stdout = &out
	require.NoError(t, runInstallServer(s))
	assert.Contains(t, out.String(), "/var/lib/pi/initial-admin-password")
	assert.NotContains(t, out.String(), "hunter2-secret", "the password itself is never printed")
}

func TestInstallServerSaysNothingAboutAPasswordFileThatIsGone(t *testing.T) {
	root := t.TempDir()
	var ran []string
	var out strings.Builder
	s := fakeServerSystem(t, root, &ran)
	s.stdout = &out
	require.NoError(t, runInstallServer(s))
	assert.NotContains(t, out.String(), "first password")
}
