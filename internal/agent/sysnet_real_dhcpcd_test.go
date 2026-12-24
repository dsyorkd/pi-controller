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

// TestRealDhcpcdChange changes a real veth interface with the real dhcpcd daemon, in a throwaway Ubuntu container
// with the dhcpcd-base package and NET_ADMIN (PI_DHCPCD_REAL=1). The container has no systemd, so a stand-in
// `systemctl` says the dhcpcd service is active; everything else is the real tool.
func TestRealDhcpcdChange(t *testing.T) {
	if os.Getenv("PI_DHCPCD_REAL") != "1" {
		t.Skip("set PI_DHCPCD_REAL=1 inside a throwaway container to run against real dhcpcd")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return string(out)
	}
	require.NoError(t, os.WriteFile("/usr/local/bin/systemctl", []byte("#!/bin/sh\n[ \"$1 $2 $3\" = \"is-active dhcpcd \" ] && echo active && exit 0\nexit 1\n"), 0o755))
	sh("ip", "link", "add", "lab0", "type", "veth", "peer", "name", "lab1")
	sh("ip", "link", "set", "lab0", "up")
	sh("ip", "link", "set", "lab1", "up")
	// nodev: without udev the daemon would wait forever for the interface to be "initialised".
	orig := "# the node's own file\nnodev\nallowinterfaces lab0\nnoipv6rs\n\n# test port\ninterface lab0\n    # fixed\n    static ip_address=192.0.2.9/24\n    static routers=192.0.2.1\n"
	require.NoError(t, os.MkdirAll("/var/lib/dhcpcd", 0o755))
	require.NoError(t, os.WriteFile("/etc/dhcpcd.conf", []byte(orig), 0o644))
	sh("dhcpcd", "-b", "-q")
	require.Eventually(t, func() bool {
		o, _ := exec.Command("ip", "-4", "-o", "addr", "show", "dev", "lab0").Output()
		return strings.Contains(string(o), "192.0.2.9/24")
	}, 30*time.Second, 500*time.Millisecond)
	t.Cleanup(func() { _ = exec.Command("dhcpcd", "-x").Run() })

	e := realSysEnv()
	req := netReq("lab0", "static", "192.0.2.50/24", "192.0.2.1")
	p, err := networkChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	t.Logf("plan: %s -> %s", p.Before, p.After)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 5)
	require.NoError(t, err)
	file, _ := os.ReadFile("/etc/dhcpcd.conf")
	t.Logf("file now:\n%s", file)
	now := sh("ip", "-4", "-o", "addr", "show", "dev", "lab0")
	t.Logf("after:\n%s", now)
	assert.Contains(t, now, "192.0.2.50/24")
	assert.NotContains(t, now, "192.0.2.9/24", "the old address is gone, not added next to the new one")

	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 40*time.Second, 100*time.Millisecond)
	back, _ := os.ReadFile("/etc/dhcpcd.conf")
	assert.Equal(t, orig, string(back), "the whole file is back byte for byte")
	require.Eventually(t, func() bool {
		o, _ := exec.Command("ip", "-4", "-o", "addr", "show", "dev", "lab0").Output()
		return strings.Contains(string(o), "192.0.2.9/24") && !strings.Contains(string(o), "192.0.2.50/24")
	}, 30*time.Second, 500*time.Millisecond)
}
