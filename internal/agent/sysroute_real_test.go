package agent

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealMTUAndRouteChanges changes the MTU of a real (dummy) interface and adds and removes a real static route with
// the real ip tool, in a throw-away container that has its own network namespace (PI_ROUTE_REAL=1). The interface is
// made by the test, so nothing the container needs is touched. PI_ROUTE_REQUIRE=1 makes a kernel without dummy
// interfaces a failure.
func TestRealMTUAndRouteChanges(t *testing.T) {
	if os.Getenv("PI_ROUTE_REAL") != "1" {
		t.Skip("set PI_ROUTE_REAL=1 (as root, with iproute2, in a container with NET_ADMIN) to run against the real ip tool")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("ip is not installed")
	}
	const dev = "pictl0"
	if out, err := exec.Command("ip", "link", "add", dev, "type", "dummy").CombinedOutput(); err != nil {
		if os.Getenv("PI_ROUTE_REQUIRE") == "1" {
			t.Fatalf("this kernel cannot make a dummy interface: %v %s", err, out)
		}
		t.Skip("this kernel cannot make a dummy interface")
	}
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", dev).Run() })
	for _, a := range [][]string{{"addr", "add", "172.31.250.1/24", "dev", dev}, {"link", "set", dev, "up"}} {
		out, err := exec.Command("ip", a...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	e := realSysEnv()
	ctx := context.Background()
	c := newChanges(t)

	// the interface's own network is a route on the link, which is never removed from here
	p, err := routeChange{}.plan(ctx, e, routeDel("172.31.250.0/24", "", dev))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "directly on")

	// a route through a gateway on that network
	add := routeAdd("10.77.0.0/16", "172.31.250.9", dev)
	p, err = routeChange{}.plan(ctx, e, add)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	st, err := c.apply(ctx, e, add, 60)
	require.NoError(t, err)
	require.NoError(t, routeChange{}.verify(ctx, e, add))
	out, err := exec.Command("ip", "-4", "route", "show", "10.77.0.0/16").CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, string(out), "via 172.31.250.9 dev "+dev)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)

	// removed again, and not confirmed: it comes back by itself
	del := routeDel("10.77.0.0/16", "", dev)
	st, err = c.apply(ctx, e, del, 1)
	require.NoError(t, err)
	require.NoError(t, routeChange{}.verify(ctx, e, del))
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 200*time.Millisecond)
	out, _ = exec.Command("ip", "-4", "route", "show", "10.77.0.0/16").CombinedOutput()
	assert.Contains(t, string(out), "via 172.31.250.9", "the route is back")

	// the MTU, unconfirmed, goes back
	m := mtuSet(dev, 1400)
	st, err = c.apply(ctx, e, m, 1)
	require.NoError(t, err)
	assert.Equal(t, 1400, devMTU(e, dev))
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 200*time.Millisecond)
	assert.Equal(t, 1500, devMTU(e, dev))

	// the route removed for good, and the kernel's table agrees with the page's view
	st, err = c.apply(ctx, e, del, 60)
	require.NoError(t, err)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	for _, r := range networkRoutes(e.fs) {
		assert.NotEqual(t, "10.77.0.0/16", r.Dest)
	}
}
