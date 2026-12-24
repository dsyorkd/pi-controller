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

// TestRealIfupdownChange changes a real veth interface with the real ifupdown, in a throwaway Ubuntu container
// with the ifupdown package and NET_ADMIN (PI_IFUPDOWN_REAL=1).
func TestRealIfupdownChange(t *testing.T) {
	if os.Getenv("PI_IFUPDOWN_REAL") != "1" {
		t.Skip("set PI_IFUPDOWN_REAL=1 inside a throwaway container to run against real ifupdown")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	sh("ip", "link", "add", "lab0", "type", "veth", "peer", "name", "lab1")
	sh("ip", "link", "set", "lab1", "up")
	require.NoError(t, os.MkdirAll("/etc/network/interfaces.d", 0o755))
	orig := "# the node's own file\nauto lo\niface lo inet loopback\n\nsource /etc/network/interfaces.d/*\n"
	require.NoError(t, os.WriteFile("/etc/network/interfaces", []byte(orig), 0o644))
	stanza := "# test port\nauto lab0\niface lab0 inet static\n    # fixed\n    address 192.0.2.9\n    netmask 255.255.255.0\n"
	require.NoError(t, os.WriteFile("/etc/network/interfaces.d/lab0", []byte(stanza), 0o644))
	sh("ifup", "lab0")
	t.Logf("before:\n%s", sh("ip", "-4", "-o", "addr", "show", "dev", "lab0"))

	e := realSysEnv()
	req := netReq("lab0", "static", "192.0.2.50/24", "")
	p, err := networkChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	t.Logf("plan: %s -> %s", p.Before, p.After)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 5)
	require.NoError(t, err)
	file, _ := os.ReadFile("/etc/network/interfaces.d/lab0")
	t.Logf("file now:\n%s", file)
	now := sh("ip", "-4", "-o", "addr", "show", "dev", "lab0")
	t.Logf("after:\n%s", now)
	assert.Contains(t, now, "192.0.2.50/24")
	assert.NotContains(t, now, "192.0.2.9/24", "the old address is gone, not added next to the new one")
	main, _ := os.ReadFile("/etc/network/interfaces")
	assert.Equal(t, orig, string(main), "the main file is untouched")

	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 100*time.Millisecond)
	back, _ := os.ReadFile("/etc/network/interfaces.d/lab0")
	assert.Equal(t, stanza, string(back), "the whole file is back byte for byte")
	after := sh("ip", "-4", "-o", "addr", "show", "dev", "lab0")
	t.Logf("after undo:\n%s", after)
	assert.True(t, strings.Contains(after, "192.0.2.9/24") && !strings.Contains(after, "192.0.2.50/24"))
}
