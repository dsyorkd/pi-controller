package agent

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Runs the guard for real: as root, on a throwaway machine such as a CI runner (it makes a user, writes units and loads
// nftables rules). Set PI_CI_REAL=1 and PI_CI_EXE to a built pi-agent. Nothing here runs without both.
func TestRealCIGuard(t *testing.T) {
	exe := os.Getenv("PI_CI_EXE")
	if os.Getenv("PI_CI_REAL") != "1" || exe == "" || os.Geteuid() != 0 {
		t.Skip("set PI_CI_REAL=1 and PI_CI_EXE=<pi-agent>, and run as root on a machine you can throw away")
	}
	ctx := context.Background()
	sh := func(cmd string) (string, error) {
		out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	g := NewCIGuardForThisNode()
	g.exe = exe
	t.Cleanup(func() {
		_ = g.Disable(ctx)
		_, _ = sh("systemctl stop pi-ci-runner.service; rm -f /etc/systemd/system/pi-ci-runner.service; systemctl daemon-reload")
		_, _ = sh("loginctl disable-linger pi-ci; userdel -r pi-ci")
	})
	_, _ = sh("ip addr add 10.99.0.2/32 dev lo")
	require.Empty(t, g.Preflight(ctx), "this machine should be ready")

	// The check of a node that was never set up refuses.
	assert.Error(t, g.Check(ctx))
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "10.99.0.2", GitPort: 8000}))
	require.NoError(t, g.Check(ctx), "right after enabling, the check passes")
	out, err := sh("id -u pi-ci && grep '^pi-ci:' /etc/subuid /etc/subgid && stat -c %a /etc/pi-controller/ci/pi_ci.nft")
	require.NoError(t, err, out)
	assert.True(t, strings.HasSuffix(out, "600"), out)

	// The rules judge the job user's whole sub-id range, not only its own id, and every IPv6 and local address.
	out, err = sh("nft list table inet pi_ci")
	require.NoError(t, err, out)
	assert.Regexp(t, `meta skuid != \{ \d+, \d+-\d+ \}`, out)
	assert.Contains(t, out, "fib daddr type local reject")
	assert.Contains(t, out, "meta nfproto ipv6 reject")
	unit, err := os.ReadFile("/etc/systemd/system/pi-ci-rules.service")
	require.NoError(t, err)
	assert.Contains(t, string(unit), "After=nftables.service")

	// A stand-in runner, so the guard has something to stop.
	require.NoError(t, os.WriteFile("/etc/systemd/system/pi-ci-runner.service", []byte("[Service]\nExecStart=/bin/sleep infinity\n"), 0o644))
	_, err = sh("systemctl daemon-reload && systemctl start pi-ci-runner.service")
	require.NoError(t, err)
	active := func() bool { _, err := sh("systemctl is-active --quiet pi-ci-runner.service"); return err == nil }
	require.True(t, active(), "control: the stand-in runner is running")

	// One accepted address more is a change: the guard stops the runner by itself, within a few timer ticks.
	_, err = sh("nft add rule inet pi_ci out ip daddr 1.2.3.4 accept")
	require.NoError(t, err)
	assert.ErrorContains(t, g.Check(ctx), "were changed")
	require.Eventually(t, func() bool { return !active() }, 60*time.Second, time.Second, "the guard timer stops the runner when the rules are changed")

	// The boot path: the rules unit puts them back exactly, and the check passes again.
	_, err = sh("systemctl restart pi-ci-rules.service")
	require.NoError(t, err)
	require.NoError(t, g.Check(ctx), "the rules unit restores exactly the recorded rules")
	_, err = sh("systemctl start pi-ci-runner.service")
	require.NoError(t, err)
	require.True(t, active())

	// The rules gone altogether: the command line check refuses and stops the unit.
	_, err = sh("nft delete table inet pi_ci")
	require.NoError(t, err)
	out, err = sh(exe + " ci-check --stop-unit pi-ci-runner.service")
	assert.Error(t, err, out)
	assert.Contains(t, out, "rules are missing")
	assert.False(t, active())

	realRunnerUnpack(t, ctx, g, sh)
}

// The runner's unpack path with real rootless Podman as the job user, under the real network rules: the image is pulled
// and unpacked by the job user, the copy is checked against a sum, and only a copy that matches is installed, owned by
// root. A small public image stands in for the runner's, because the real one is on a registry that turns away shared
// CI runners now and then; what is checked is the path, not the runner.
func realRunnerUnpack(t *testing.T, ctx context.Context, g *CIGuard, sh func(string) (string, error)) {
	t.Helper()
	_, err := sh("systemctl restart pi-ci-rules.service")
	require.NoError(t, err)
	require.NoError(t, g.Check(ctx), "the rules are back")
	uid, err := g.ensureUser(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = sh("rm -rf /usr/local/lib/pi-ci-test /var/lib/pi-ci-test") })
	c := &CIRunner{g: g, r: g.r, arch: runtime.GOARCH, srcBin: "/bin/busybox",
		p: ciRunnerPaths{binary: "/usr/local/lib/pi-ci-test/act_runner", workdir: "/var/lib/pi-ci-test", config: "/usr/local/lib/pi-ci-test/runner.yaml", home: "/home/" + ciUser}}
	require.NoError(t, os.MkdirAll(c.p.workdir, 0o755))
	require.NoError(t, os.Chown(c.p.workdir, uid, uid))

	const digest = "sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	for _, src := range []string{"public.ecr.aws/docker/library/alpine", "mirror.gcr.io/library/alpine", "docker.io/library/alpine"} {
		if _, err := c.asJob(ctx, uid, "podman", "pull", "-q", src+"@"+digest); err == nil {
			c.image = src + "@" + digest
			break
		}
	}
	require.NotEmpty(t, c.image, "the test image could not be pulled from any registry")
	out, err := c.asJob(ctx, uid, "podman", "run", "--rm", "--network", "none", c.image, "sha256sum", "/bin/busybox")
	require.NoError(t, err, out)
	sum := strings.Fields(out)[0]

	c.sums = map[string]string{runtime.GOARCH: "0000000000000000000000000000000000000000000000000000000000000000"}
	err = c.installBinary(ctx, uid)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the build this agent knows")
	_, statErr := os.Stat(c.p.binary)
	assert.True(t, os.IsNotExist(statErr), "a copy that does not match is not installed")

	c.sums = map[string]string{runtime.GOARCH: sum}
	require.NoError(t, c.installBinary(ctx, uid))
	out, err = sh("stat -c '%U %a' " + c.p.binary + " && sha256sum " + c.p.binary)
	require.NoError(t, err, out)
	assert.True(t, strings.HasPrefix(out, "root 755"), out)
	assert.Contains(t, out, sum)
	_, statErr = os.Stat(c.p.workdir + "/act_runner.staged")
	assert.True(t, os.IsNotExist(statErr), "the staged copy is removed")
	left, err := c.asJob(ctx, uid, "podman", "ps", "-a", "-q")
	require.NoError(t, err, left)
	assert.Empty(t, left, "the unpacking container is removed")
}
