package bootcfg

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goodPin = "sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func good() Config {
	return Config{Server: "https://cp.lan:8080/", Token: "pij_abcdef0123456789", Pin: goodPin, Name: "rack-1"}
}

func TestConfFile(t *testing.T) {
	c := good()
	out, err := c.ConfFile()
	require.NoError(t, err)
	assert.Contains(t, out, "server=https://cp.lan:8080\n")
	assert.Contains(t, out, "token=pij_abcdef0123456789\n")
	assert.Contains(t, out, "pin="+goodPin+"\n")
	assert.Contains(t, out, "name=rack-1\n")
	assert.NotContains(t, out, "insecure")
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(*Config){
		"bad url":       func(c *Config) { c.Server = "ftp://x" },
		"shell in url":  func(c *Config) { c.Server = "https://x;rm -rf /" },
		"newline token": func(c *Config) { c.Token = "pij_abcdef01\nserver=evil" },
		"short token":   func(c *Config) { c.Token = "x" },
		"bad pin":       func(c *Config) { c.Pin = "sha256//short" },
		"bad name":      func(c *Config) { c.Name = "a b;c" },
		"http":          func(c *Config) { c.Server = "http://cp.lan" },
	}
	for name, mutate := range cases {
		c := good()
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
	c := good()
	c.Server, c.Insecure = "http://cp.lan", true
	assert.NoError(t, c.Validate())
}

func TestAddRunCmd(t *testing.T) {
	t.Run("no runcmd keeps comments", func(t *testing.T) {
		out, err := AddRunCmd([]byte("#cloud-config\n# my note\nhostname: pi\n"))
		require.NoError(t, err)
		assert.Contains(t, string(out), "# my note")
		assert.Contains(t, string(out), "runcmd:\n  - [sh, /boot/firmware/pi-join.sh]")
	})
	t.Run("existing runcmd", func(t *testing.T) {
		out, err := AddRunCmd([]byte("#cloud-config\nruncmd:\n  - [echo, hi]\n"))
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(out), "#cloud-config\n"))
		assert.Contains(t, string(out), "echo")
		assert.Contains(t, string(out), "/boot/firmware/pi-join.sh")
	})
	t.Run("idempotent", func(t *testing.T) {
		first, err := AddRunCmd([]byte("#cloud-config\nhostname: pi\n"))
		require.NoError(t, err)
		second, err := AddRunCmd(first)
		require.NoError(t, err)
		assert.Equal(t, string(first), string(second))
	})
	t.Run("not cloud-config", func(t *testing.T) {
		_, err := AddRunCmd([]byte("hostname: pi\n"))
		assert.Error(t, err)
	})
	t.Run("runcmd not a list", func(t *testing.T) {
		_, err := AddRunCmd([]byte("#cloud-config\nruncmd: nope\n"))
		assert.Error(t, err)
	})
}

func TestApply(t *testing.T) {
	boot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(boot, "user-data"), []byte("#cloud-config\nhostname: pi\n"), 0o644))
	require.NoError(t, Apply(boot, good()))
	assert.FileExists(t, filepath.Join(boot, "pi-join.conf"))
	assert.FileExists(t, filepath.Join(boot, "pi-join.sh"))
	ud, err := os.ReadFile(filepath.Join(boot, "user-data"))
	require.NoError(t, err)
	assert.Contains(t, string(ud), "pi-join.sh")
}

func TestApplyChangesNothingOnRefusal(t *testing.T) {
	// No user-data: not a cloud-init image.
	boot := t.TempDir()
	require.Error(t, Apply(boot, good()))
	assert.NoFileExists(t, filepath.Join(boot, "pi-join.conf"))

	// Bad token: user-data stays untouched.
	require.NoError(t, os.WriteFile(filepath.Join(boot, "user-data"), []byte("#cloud-config\n"), 0o644))
	c := good()
	c.Token = ""
	require.Error(t, Apply(boot, c))
	ud, _ := os.ReadFile(filepath.Join(boot, "user-data"))
	assert.Equal(t, "#cloud-config\n", string(ud))
}

// runRunner runs pi-join.sh with stub curl and sh-run install script.
func runRunner(t *testing.T, curlOK bool) (boot, out string, err error) {
	t.Helper()
	boot = t.TempDir()
	conf, cerr := (&Config{Server: "https://cp.lan:8080", Token: "pij_abcdef0123456789", Pin: goodPin, Name: "rack-1"}).ConfFile()
	require.NoError(t, cerr)
	require.NoError(t, os.WriteFile(filepath.Join(boot, ConfName), []byte(conf), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(boot, RunnerName), Runner, 0o755))

	stubs := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	// The stub curl writes a fake install script to the -o target.
	curl := "#!/bin/sh\necho \"curl $*\" >> \"$CALLS\"\n" +
		"[ \"$CURL_OK\" = 1 ] || exit 22\n" +
		"while [ $# -gt 0 ]; do [ \"$1\" = -o ] && out=$2; shift; done\n" +
		"printf '#!/bin/sh\\necho \"install $*\" >> \"$CALLS\"\\necho \"token-in-env=$PI_JOIN_TOKEN\" >> \"$CALLS\"\\n' > \"$out\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubs, "curl"), []byte(curl), 0o755))

	cmd := exec.Command("sh", filepath.Join(boot, RunnerName))
	ok := "0"
	if curlOK {
		ok = "1"
	}
	logPath := filepath.Join(t.TempDir(), "log")
	cmd.Env = []string{
		"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CALLS=" + calls, "CURL_OK=" + ok, "PI_JOIN_LOG=" + logPath,
		"PI_JOIN_ATTEMPTS=2", "PI_JOIN_RETRY_DELAY=0",
	}
	b, err := cmd.CombinedOutput()
	log, _ := os.ReadFile(calls)
	return boot, string(b) + string(log), err
}

func TestRunnerJoinsAndConsumesToken(t *testing.T) {
	boot, out, err := runRunner(t, true)
	require.NoError(t, err, out)
	assert.Contains(t, out, "--pinnedpubkey "+goodPin)
	assert.Contains(t, out, "install --server https://cp.lan:8080 --pin "+goodPin+" --name rack-1")
	assert.NotContains(t, out, "--token", "the token is not on the command line, where ps shows it")
	assert.Contains(t, out, "token-in-env=pij_abcdef0123456789", "it goes in the environment")
	assert.NoFileExists(t, filepath.Join(boot, ConfName))
	assert.NoFileExists(t, filepath.Join(boot, RunnerName))
}

func TestRunnerKeepsTokenWhenJoinFails(t *testing.T) {
	boot, _, err := runRunner(t, false)
	require.Error(t, err)
	assert.FileExists(t, filepath.Join(boot, ConfName))
	assert.FileExists(t, filepath.Join(boot, RunnerName))
}
