package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Runs the SSH view against a real sshd in a throw-away container: PI_SSH_REAL=1. The container has a
// user "alice" (in sudo or wheel) with one key, a user "bob" with none, and a drop-in that turns passwords off.
func TestRealSSHView(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" {
		t.Skip("runs only inside a container with sshd (PI_SSH_REAL=1)")
	}
	r := collectSSH(context.Background(), realSysEnv())
	require.True(t, r.Installed)
	t.Logf("service=%s/%s ports=%v dropins=%v valid=%v selinux=%q", r.Service, r.ServiceState, r.Ports, r.DropinsRead, r.ConfigValid, r.Selinux)
	for _, s := range r.Settings {
		t.Logf("setting %s=%s (%s) %s", s.Name, s.Value, s.Source, s.Note)
	}
	for _, u := range r.Users {
		t.Logf("user %s sudo=%v allowed=%v pw=%s keys=%d warn=%v", u.Name, u.Sudo, u.Allowed, u.PasswordAuth, len(u.Keys), u.Warnings)
	}
	t.Logf("warnings: %v", r.Warnings)
	assert.True(t, r.SettingsKnown)
	assert.True(t, r.ConfigValid, r.ConfigError)
	assert.True(t, r.DropinsRead)
	assert.Contains(t, r.Ports, int32(22))
	assert.NotEmpty(t, r.HostKeys)
	var alice, bob bool
	for _, u := range r.Users {
		switch u.Name {
		case "alice":
			alice = true
			assert.True(t, u.Sudo)
			assert.Len(t, u.Keys, 1)
			assert.Equal(t, "no", u.PasswordAuth, "the drop-in wins over the main file")
		case "bob":
			bob = true
			assert.Empty(t, u.Keys)
			assert.False(t, u.Allowed, "AllowUsers leaves bob out")
		}
	}
	assert.True(t, alice && bob)
	pw := ""
	for _, s := range r.Settings {
		if s.Name == "passwordauthentication" {
			pw = s.Source + " " + s.Value
		}
	}
	assert.True(t, strings.HasPrefix(pw, "/etc/ssh/sshd_config.d/10-pi.conf:"), pw)
}

// Changes a real sshd: a new port and passwords on, then a roll back (PI_SSH_REAL=1, in the container).
func TestRealSSHChangeAndRollBack(t *testing.T) {
	if os.Getenv("PI_SSH_REAL") != "1" {
		t.Skip("runs only inside a container with sshd (PI_SSH_REAL=1)")
	}
	e := realSysEnv()
	c := newChanges(t)
	ch := sshSet("yes", "", "2222")
	plan, err := c.plan(context.Background(), e, ch)
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	t.Logf("plan: %v warnings=%v", plan.Steps, plan.Warnings)
	st, err := c.apply(context.Background(), e, ch, 3)
	require.NoError(t, err)
	require.NoError(t, sshChange{}.verify(context.Background(), e, ch), "sshd answers on the new port and has the new values")
	r := collectSSH(context.Background(), e)
	assert.Contains(t, r.Ports, int32(2222))
	assert.Equal(t, []int32{2222}, r.Ports, "with no Port line of their own the new port replaces the default")
	require.NoError(t, sshBannerCheck(context.Background(), "127.0.0.1:2222"))
	// Not confirmed: it goes back by itself.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 20*time.Second, 100*time.Millisecond)
	_, statErr := os.Stat(sshDropIn)
	assert.True(t, os.IsNotExist(statErr))
	require.Eventually(t, func() bool { return !containsPort(collectSSH(context.Background(), e).Ports, 2222) }, 10*time.Second, 200*time.Millisecond)
	assert.Contains(t, collectSSH(context.Background(), e).Ports, int32(22))
	// A closed-off key is refused, judged by sshd itself.
	p, err := c.plan(context.Background(), e, sshSet("no", "no", ""))
	require.NoError(t, err)
	t.Logf("password off + root closed: refused=%q kept=%v", p.Refused, p.KeptOpen)
}
