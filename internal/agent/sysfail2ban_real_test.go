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

// TestRealFail2banBanAndUnban bans and lets back in an address with a real fail2ban server, in a throwaway Ubuntu
// container with the fail2ban package (PI_F2B_REAL=1). The container has no systemd, so a stand-in `systemctl`
// says the service is active; the jail uses the dummy action so nothing touches a firewall.
func TestRealFail2banBanAndUnban(t *testing.T) {
	if os.Getenv("PI_F2B_REAL") != "1" {
		t.Skip("set PI_F2B_REAL=1 inside a throwaway container to run against real fail2ban")
	}
	sh := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
		return string(out)
	}
	require.NoError(t, os.WriteFile("/usr/local/bin/systemctl", []byte("#!/bin/sh\n[ \"$1 $2\" = \"is-active fail2ban\" ] && echo active && exit 0\nexit 1\n"), 0o755))
	require.NoError(t, os.WriteFile("/tmp/lab.log", nil, 0o644))
	require.NoError(t, os.MkdirAll("/etc/fail2ban/jail.d", 0o755))
	require.NoError(t, os.WriteFile("/etc/fail2ban/jail.d/lab.local", []byte("[DEFAULT]\nbanaction = dummy\n[lab]\nenabled = true\nfilter = sshd\nlogpath = /tmp/lab.log\nbackend = polling\nbantime = 600\n"), 0o644))
	sh("fail2ban-client", "-x", "start")
	t.Cleanup(func() { _ = exec.Command("fail2ban-client", "stop").Run() })
	require.Eventually(t, func() bool { return exec.Command("fail2ban-client", "ping").Run() == nil }, 20*time.Second, 200*time.Millisecond)

	e := realSysEnv()
	ctx := context.Background()
	req := f2bReq(secF2BBan, "lab", "203.0.113.50")
	p, err := securityChange{}.plan(ctx, e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	c := newChanges(t)
	st, err := c.apply(ctx, e, req, 5)
	require.NoError(t, err)
	t.Logf("status after the ban:\n%s", sh("fail2ban-client", "status", "lab"))
	assert.Contains(t, sh("fail2ban-client", "status", "lab"), "203.0.113.50")
	f := securityFail2ban(ctx, e)
	var lab []string
	for _, j := range f.Jails {
		if j.Name == "lab" {
			lab = j.BannedIps
		}
	}
	assert.Equal(t, []string{"203.0.113.50"}, lab)
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 100*time.Millisecond)
	assert.NotContains(t, sh("fail2ban-client", "status", "lab"), "203.0.113.50", "not confirmed: lifted again")

	sh("fail2ban-client", "set", "lab", "banip", "203.0.113.51")
	c2 := newChanges(t)
	st2, err := c2.apply(ctx, e, f2bReq(secF2BUnban, "lab", "203.0.113.51"), 5)
	require.NoError(t, err)
	assert.NotContains(t, sh("fail2ban-client", "status", "lab"), "203.0.113.51")
	require.Eventually(t, func() bool { g, _ := c2.get(e, st2.ChangeId); return g != nil && g.State == changeReverted }, 30*time.Second, 100*time.Millisecond)
	assert.Contains(t, sh("fail2ban-client", "status", "lab"), "203.0.113.51", "not confirmed: banned again")
}
