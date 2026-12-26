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

// TestRealNetworkManagerConfirmRollBackAndRestart runs the address change against a real NetworkManager the way a
// person meets it: a change that is confirmed stays, a change that is not confirmed rolls back to the confirmed
// one, and a restarted agent finishes a change that was cut short or is still waiting. Gated: PI_NM_REAL=1, in a
// privileged container that runs NetworkManager (test/real/systemd-box.sh). It makes its own bridge, br8.
func TestRealNetworkManagerConfirmRollBackAndRestart(t *testing.T) {
	if os.Getenv("PI_NM_REAL") != "1" {
		t.Skip("set PI_NM_REAL=1 in a privileged container that runs NetworkManager")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	_ = exec.Command("nmcli", "connection", "delete", "pi-real8").Run()
	sh("nmcli", "connection", "add", "type", "bridge", "ifname", "br8", "con-name", "pi-real8", "stp", "no",
		"ipv4.method", "manual", "ipv4.addresses", "10.78.0.2/24", "ipv4.gateway", "10.78.0.1")
	t.Cleanup(func() { _ = exec.Command("nmcli", "connection", "delete", "pi-real8").Run() })
	sh("nmcli", "connection", "up", "pi-real8")
	has := func(addr string) bool {
		out, _ := exec.Command("ip", "-4", "-o", "addr", "show", "br8").CombinedOutput()
		return strings.Contains(string(out), addr)
	}
	require.Eventually(t, has2(has, "10.78.0.2/24"), 10*time.Second, 200*time.Millisecond)
	profile := func() string {
		return sh("nmcli", "-g", "ipv4.method,ipv4.addresses,ipv4.gateway", "connection", "show", "pi-real8")
	}
	e := realSysEnv()
	ctx := context.Background()
	stopTimer := func(c *changes, id string) {
		c.mu.Lock()
		if tm := c.timers[id]; tm != nil {
			tm.Stop()
		}
		c.mu.Unlock()
	}

	// 1. A change that is confirmed stays: the address is on the bridge and in the saved connection.
	c := newChanges(t)
	st, err := c.apply(ctx, e, netReq("br8", "static", "10.78.0.20/24", "10.78.0.1"), 60)
	require.NoError(t, err)
	require.Eventually(t, has2(has, "10.78.0.20/24"), 10*time.Second, 200*time.Millisecond)
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	g, err := c.get(e, st.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeDone, g.State)
	assert.Contains(t, profile(), "10.78.0.20/24", "NetworkManager keeps it")
	confirmed := profile()

	// 2. A change that is not confirmed rolls back to the confirmed one, not to the original.
	st, err = c.apply(ctx, e, netReq("br8", "static", "10.78.0.30/24", "10.78.0.1"), 60)
	require.NoError(t, err)
	require.Eventually(t, has2(has, "10.78.0.30/24"), 10*time.Second, 200*time.Millisecond)
	stopTimer(c, st.ChangeId)
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	require.Eventually(t, has2(has, "10.78.0.20/24"), 10*time.Second, 200*time.Millisecond)
	assert.False(t, has("10.78.0.30/24"))
	assert.Equal(t, confirmed, profile())

	// 3. The agent restarts while a change is still waiting for its confirmation: the new agent keeps watching
	// and rolls it back at the deadline.
	st, err = c.apply(ctx, e, netReq("br8", "static", "10.78.0.40/24", "10.78.0.1"), 4)
	require.NoError(t, err)
	require.Eventually(t, has2(has, "10.78.0.40/24"), 10*time.Second, 200*time.Millisecond)
	c.shutdown() // the old agent is gone
	c2 := restartedChanges(t, c)
	c2.recoverAll(e)
	require.Eventually(t, func() bool { g, _ := c2.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 200*time.Millisecond)
	require.Eventually(t, has2(has, "10.78.0.20/24"), 10*time.Second, 200*time.Millisecond)
	assert.Equal(t, confirmed, profile())

	// 4. The agent dies half-way through applying: the change is on the network but never finished. The restarted
	// agent finds it recorded as applying and undoes it with the steps the old agent wrote down.
	st, err = c2.apply(ctx, e, netReq("br8", "static", "10.78.0.50/24", "10.78.0.1"), 120)
	require.NoError(t, err)
	require.Eventually(t, has2(has, "10.78.0.50/24"), 10*time.Second, 200*time.Millisecond)
	stopTimer(c2, st.ChangeId)
	c2.shutdown()
	c3 := restartedChanges(t, c2)
	rec := c3.find(st.ChangeId)
	if rec == nil {
		for _, r := range c3.load() {
			if r.ID == st.ChangeId {
				rec = r
			}
		}
	}
	require.NotNil(t, rec, "the change is on disk")
	require.NotEmpty(t, rec.Undo, "the old agent wrote down how to undo it")
	rec.State = changeApplying
	c3.save(rec)
	c3.recoverAll(e)
	require.Eventually(t, func() bool { g, _ := c3.get(e, st.ChangeId); return g != nil && g.State == changeFailed }, 30*time.Second, 200*time.Millisecond)
	require.Eventually(t, has2(has, "10.78.0.20/24"), 10*time.Second, 200*time.Millisecond)
	assert.False(t, has("10.78.0.50/24"))
	assert.Equal(t, confirmed, profile())
}

func has2(has func(string) bool, addr string) func() bool { return func() bool { return has(addr) } }

// restartedChanges is a new agent over the journal of an old one.
func restartedChanges(t *testing.T, old *changes) *changes {
	t.Helper()
	c := &changes{dir: old.dir, timers: map[string]*time.Timer{}}
	t.Cleanup(c.shutdown)
	return c
}
