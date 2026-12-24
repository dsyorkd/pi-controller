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

// TestNetworkManagerForReal runs the changes against a real NetworkManager. It
// needs a privileged container with NetworkManager (and udev, or NM leaves
// every device unmanaged) running, and root; it is off unless PI_NM_REAL=1, so
// the normal run and CI are unchanged. It makes its own bridge, br9, so
// nothing the machine uses is touched.
func TestNetworkManagerForReal(t *testing.T) {
	if os.Getenv("PI_NM_REAL") != "1" {
		t.Skip("set PI_NM_REAL=1 in a privileged container that runs NetworkManager")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	exec.Command("nmcli", "connection", "delete", "pi-real").Run()
	sh("nmcli", "connection", "add", "type", "bridge", "ifname", "br9", "con-name", "pi-real", "stp", "no",
		"ipv4.method", "manual", "ipv4.addresses", "10.77.0.2/24", "ipv4.gateway", "10.77.0.1")
	t.Cleanup(func() { exec.Command("nmcli", "connection", "delete", "pi-real").Run() })
	sh("nmcli", "connection", "up", "pi-real")
	require.Eventually(t, func() bool { return strings.Contains(sh("ip", "-4", "-o", "addr", "show", "br9"), "10.77.0.2/24") }, 10*time.Second, 200*time.Millisecond)

	e := realSysEnv()
	c := newChanges(t)
	dnsProbe = func(context.Context, string) error { return nil }
	t.Cleanup(func() { dnsProbe = probeDNSServer })
	profile := func() string {
		return sh("nmcli", "-g", "ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.ignore-auto-dns", "connection", "show", "pi-real")
	}
	before := profile()

	// A new address: applied, seen by NetworkManager, then rolled back.
	st, err := c.apply(context.Background(), e, netReq("br9", "static", "10.77.0.9/24", "10.77.0.1"), 60)
	require.NoError(t, err)
	assert.Contains(t, sh("ip", "-4", "-o", "addr", "show", "br9"), "10.77.0.9/24")
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	require.Eventually(t, func() bool { return strings.Contains(sh("ip", "-4", "-o", "addr", "show", "br9"), "10.77.0.2/24") }, 10*time.Second, 200*time.Millisecond)
	assert.Equal(t, before, profile())

	// DNS on that connection, then back.
	req := dnsChangeReq("9.9.9.9", "1.1.1.1")
	req.Interface = "br9"
	st, err = c.apply(context.Background(), e, req, 60)
	require.NoError(t, err)
	assert.Contains(t, profile(), "9.9.9.9,1.1.1.1")
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	assert.Equal(t, before, profile())
}
