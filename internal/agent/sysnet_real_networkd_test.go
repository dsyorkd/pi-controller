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
)

// TestRealNetworkdChange runs the network change against a real systemd-networkd. It needs a privileged container
// that runs systemd as its init, and it is off unless PI_NETWORKD_REAL=1 (see test/real/networkd.sh, which makes
// that container). It makes its own bridge and veth pair, so nothing the machine uses is touched: the pair lives in the
// container's own network namespace.
func TestRealNetworkdChange(t *testing.T) {
	if os.Getenv("PI_NETWORKD_REAL") != "1" {
		t.Skip("set PI_NETWORKD_REAL=1 inside a throwaway container that runs systemd to run this")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	const base = "/etc/systemd/network/10-br0.network"
	const dropIn = base + ".d/90-pi-controller.conf"
	// The page does not change a veth (the cluster network owns those), so the device is a bridge; a veth pair
	// is its port, which gives it a carrier.
	sh("ip", "link", "add", "br0", "type", "bridge")
	sh("ip", "link", "add", "p0", "type", "veth", "peer", "name", "p1")
	sh("ip", "link", "set", "p1", "master", "br0")
	sh("ip", "link", "set", "p0", "up")
	sh("ip", "link", "set", "p1", "up")
	t.Cleanup(func() {
		_ = exec.Command("ip", "link", "del", "br0").Run()
		_ = exec.Command("ip", "link", "del", "p0").Run()
		_ = os.Remove(base)
		_ = os.RemoveAll(base + ".d")
		_ = exec.Command("networkctl", "reload").Run()
	})
	require.NoError(t, os.MkdirAll("/etc/systemd/network", 0o755))
	require.NoError(t, os.WriteFile(base, []byte("[Match]\nName=br0\n\n[Network]\nDHCP=yes\n"), 0o644))
	sh("systemctl", "restart", "systemd-networkd")
	sh("ip", "link", "set", "br0", "up")
	require.Eventually(t, func() bool {
		out, _ := exec.Command("networkctl", "status", "--no-pager", "br0").CombinedOutput()
		return strings.Contains(string(out), base)
	}, 20*time.Second, 200*time.Millisecond, "networkd manages br0 with the file")

	e := realSysEnv()
	require.True(t, networkdInUse(context.Background(), e), "systemd-networkd is running")
	c := newChanges(t)
	addrs := func() string { return sh("ip", "-4", "-o", "addr", "show", "br0") }
	routes := func() string {
		out, _ := exec.Command("ip", "route", "show", "dev", "br0").CombinedOutput()
		return string(out)
	}

	// A static address: written as a drop-in beside the file, applied by networkd, then rolled back.
	st, err := c.apply(context.Background(), e, netReq("br0", "static", "192.0.2.50/24", "192.0.2.1"), 60)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return strings.Contains(addrs(), "192.0.2.50/24") }, 15*time.Second, 200*time.Millisecond, "networkd applied the address")
	assert.Contains(t, routes(), "default via 192.0.2.1")
	written, err := os.ReadFile(dropIn)
	require.NoError(t, err, "the change is a drop-in")
	t.Logf("drop-in:\n%s", written)
	orig, _ := os.ReadFile(base)
	assert.Equal(t, "[Match]\nName=br0\n\n[Network]\nDHCP=yes\n", string(orig), "the person's own file is not edited")

	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	require.Eventually(t, func() bool { return !strings.Contains(addrs(), "192.0.2.50/24") }, 15*time.Second, 200*time.Millisecond, "the address is gone after the undo")
	assert.NotContains(t, routes(), "192.0.2.1")
	_, err = os.Stat(dropIn)
	assert.True(t, os.IsNotExist(err), "the drop-in is removed by the undo")
	after, _ := os.ReadFile(base)
	assert.Equal(t, string(orig), string(after))
}
