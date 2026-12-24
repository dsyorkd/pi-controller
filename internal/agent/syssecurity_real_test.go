package agent

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealSecurityView reads a real node's sudoers, shadow, auth log and unattended-upgrades. It only runs inside
// the disposable container set up by the recipe in the design notes (PI_SEC_REAL=1).
func TestRealSecurityView(t *testing.T) {
	if os.Getenv("PI_SEC_REAL") != "1" {
		t.Skip("set PI_SEC_REAL=1 inside a throwaway container to run against real tools")
	}
	r := collectSecurity(context.Background(), realSysEnv())
	t.Logf("%s", r.String())

	require.True(t, r.AutoUpdates.Installed)
	assert.Equal(t, "unattended-upgrades", r.AutoUpdates.Tool)

	require.True(t, r.SudoKnown)
	found := map[string]bool{}
	for _, s := range r.SudoRules {
		if s.Who == "alice" && s.Nopasswd && s.AllCommands {
			found["alice"] = true
		}
		if s.Who == "bkp" && s.Nopasswd && !s.AllCommands && strings.Contains(s.Commands, "rsync") {
			found["bkp"] = true
		}
	}
	assert.True(t, found["alice"] && found["bkp"], "real sudoers.d rules")

	require.True(t, r.AccountsKnown)
	states := map[string]string{}
	for _, a := range r.Accounts {
		states[a.Name] = a.State
	}
	assert.Equal(t, "empty_password", states["nopass"])
	assert.Equal(t, "ok", states["alice"])
	for _, a := range r.Accounts {
		if a.Name == "bkp" {
			assert.False(t, a.Sudo, "a rsync-only rule is not full sudo")
			assert.True(t, a.LimitedSudo)
		}
		if a.Name == "alice" {
			assert.True(t, a.Sudo)
		}
	}
	assert.True(t, r.SudoKnown, r.SudoDetail)

	require.True(t, r.Logins.Known, r.Logins.Detail)
	assert.GreaterOrEqual(t, r.Logins.Total, int32(2))
	var seen bool
	for _, f := range r.Logins.Top {
		if f.User == "mallory" {
			seen = true
		}
	}
	assert.True(t, seen, "the failed login for mallory is counted")
	assert.NotContains(t, r.String(), "$6$", "no hash")
}
