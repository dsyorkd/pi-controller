package enroll

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerURL(t *testing.T) {
	for _, ok := range []string{"https://cp.lan:8080", "https://10.0.0.2", "http://[fd00::1]:8080/"} {
		_, err := ServerURL(ok)
		assert.NoError(t, err, ok)
	}
	for _, bad := range []string{
		"", "cp.lan:8080", "ftp://cp", "https://", "https://cp/path", "https://user@cp",
		"https://cp?x=1", "https://cp;reboot", "https://$(id)", "https://a b", "https://cp'x",
	} {
		_, err := ServerURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestInstallCommand(t *testing.T) {
	assert.Equal(t,
		"curl -fsSL -k --pinnedpubkey 'sha256//abc=' 'https://cp:8080/install.sh' | sudo sh -s -- --server 'https://cp:8080' --token 'pij_1' --pin 'sha256//abc='",
		InstallCommand("https://cp:8080", "sha256//abc=", "pij_1"))
	assert.Equal(t,
		"curl -fsSL 'https://cp/install.sh' | sudo sh -s -- --server 'https://cp' --token 'pij_1'",
		InstallCommand("https://cp", "", "pij_1"))
	assert.Equal(t,
		"curl -fsSL 'http://cp:8080/install.sh' | sudo sh -s -- --server 'http://cp:8080' --token 'pij_1' --insecure",
		InstallCommand("http://cp:8080", "", "pij_1"))
}

func TestPinnedTLSConfig(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()

	get := func(pin string) error {
		cfg, err := PinnedTLSConfig(pin)
		require.NoError(t, err)
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
		resp, err := client.Get(srv.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	assert.NoError(t, get(Pin(srv.Certificate())))
	assert.ErrorContains(t, get("sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="), "does not match")

	for _, bad := range []string{"", "abc", "sha256//", "sha256//not-base64!"} {
		_, err := PinnedTLSConfig(bad)
		assert.Error(t, err, bad)
	}
}

// runInstaller runs the script against stand-ins for the system commands it
// uses, installing under a temporary root.
func runInstaller(t *testing.T, root, joinExit string, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	stubs := t.TempDir()
	for name, body := range map[string]string{
		"uname":     `[ "$1" = -s ] && echo Linux || echo aarch64`,
		"id":        `echo 0`,
		"sleep":     `:`,
		"systemctl": `echo "systemctl $*" >>"$CALLS"`,
		// Writes a fake pi binary wherever -o points.
		"curl": `echo "curl $*" >>"$CALLS"
while [ "$1" != -o ]; do shift; done
printf '#!/bin/sh\n[ "$1" = version ] && exit 0\necho "pi $* token=$PI_JOIN_TOKEN" >>"$CALLS"\nexit %s\n' "$JOIN_EXIT" >"$2"`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	}
	calls := filepath.Join(root, "calls")
	cmd := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
	cmd.Stdin = strings.NewReader(string(Script))
	cmd.Env = []string{
		"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"PI_INSTALL_ROOT=" + root, "CALLS=" + calls, "JOIN_EXIT=" + joinExit,
	}
	out, err := cmd.CombinedOutput()
	log, _ := os.ReadFile(calls)
	return string(out) + string(log), err
}

func TestInstallScript(t *testing.T) {
	root := t.TempDir()
	out, err := runInstaller(t, root, "0",
		"--server", "https://cp.lan:8080", "--token", "pij_secret", "--pin", "sha256//abc=")
	require.NoError(t, err, out)

	assert.Contains(t, out, "--pinnedpubkey sha256//abc=")
	assert.Contains(t, out, "/download/pi-linux-arm64")
	assert.Contains(t, out, "--controller https://cp.lan:8080")
	assert.Contains(t, out, "token=pij_secret")
	assert.Contains(t, out, "systemctl enable pi-client.service")

	conf, err := os.ReadFile(filepath.Join(root, "etc/pi/pi.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(conf), "serve: false")
	assert.Contains(t, string(conf), `server_address: "cp.lan"`)
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/pi-client.service"))
	require.NoError(t, err)
	assert.Contains(t, string(unit), "ExecStart="+root+"/usr/local/bin/pi --config "+root+"/etc/pi/pi.yaml")
	assert.Contains(t, string(unit), "KillMode=mixed", "stopping the service must not kill an installer partway")
	assert.Contains(t, string(unit), "TimeoutStopSec=1800")
	assert.FileExists(t, filepath.Join(root, "usr/local/bin/pi"))
}

func TestInstallScriptFailedJoinChangesNothing(t *testing.T) {
	root := t.TempDir()
	out, err := runInstaller(t, root, "1", "--server", "https://cp:8080", "--token", "pij_used")
	require.Error(t, err)
	assert.Contains(t, out, "join failed")
	assert.NotContains(t, out, "systemctl enable")
	for _, path := range []string{"usr/local/bin/pi", "usr/local/bin/pi.new", "etc/pi/pi.yaml", "etc/pi/pi.yaml.new"} {
		assert.NoFileExists(t, filepath.Join(root, path))
	}
}

func TestInstallScriptRefusals(t *testing.T) {
	out, err := runInstaller(t, t.TempDir(), "0", "--server", "http://cp", "--token", "pij_1")
	require.Error(t, err)
	assert.Contains(t, out, "--insecure")

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc/pi"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/pi/pi.yaml"), []byte("serve: true\n"), 0o600))
	out, err = runInstaller(t, root, "0", "--server", "https://cp", "--token", "pij_1")
	require.Error(t, err)
	assert.Contains(t, out, "serves the API and UI")
	assert.NotContains(t, out, "curl ")
}
