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

// aptDump is what apt itself says about the settings this page changes.
func aptDump(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("apt-config", "dump").CombinedOutput()
	require.NoError(t, err, string(out))
	var keep []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "APT::Periodic::Unattended-Upgrade") || strings.HasPrefix(l, "APT::Periodic::Update-Package-Lists") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

func realTimers(t *testing.T, enabled bool) {
	t.Helper()
	for _, u := range aptTimers {
		if enabled {
			require.NoError(t, os.WriteFile("/tmp/timerstate/"+u, nil, 0o644))
		} else {
			_ = os.Remove("/tmp/timerstate/" + u)
		}
	}
	_ = os.WriteFile("/tmp/timers.log", nil, 0o644)
}

func realTimerLog(t *testing.T) string {
	b, _ := os.ReadFile("/tmp/timers.log")
	return string(b)
}

// TestRealAutomaticUpdates turns automatic updates on and off with the real apt in a throwaway Ubuntu container
// (PI_SEC_REAL=1). The container has no systemd, so a small systemctl stand-in remembers the timers; apt-config
// and the files are real.
func TestRealAutomaticUpdates(t *testing.T) {
	if os.Getenv("PI_SEC_REAL") != "1" {
		t.Skip("set PI_SEC_REAL=1 inside a throwaway container to run against real tools")
	}
	ctx := context.Background()
	e := realSysEnv()
	conf := "/etc/apt/apt.conf.d/"
	reset := func() {
		for _, f := range []string{aptAutoFile, conf + "30nested", conf + "31comment", conf + "20auto-upgrades.disabled"} {
			_ = os.Remove(f)
		}
		require.NoError(t, os.WriteFile(conf+"20auto-upgrades", []byte("APT::Periodic::Update-Package-Lists \"0\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n"), 0o644))
	}
	waitReverted := func(c *changes, id string) {
		require.Eventually(t, func() bool { g, _ := c.get(e, id); return g != nil && g.State == changeReverted }, 30*time.Second, 100*time.Millisecond)
	}

	t.Run("off then undo, package-list refreshing untouched", func(t *testing.T) {
		reset()
		realTimers(t, true)
		c := newChanges(t)
		before := aptDump(t)
		t.Logf("before:\n%s", before)
		st, err := c.apply(ctx, e, autoUpdates("no"), 5)
		require.NoError(t, err)
		require.NoError(t, securityChange{}.verify(ctx, e, autoUpdates("no")))
		off := aptDump(t)
		t.Logf("after off:\n%s", off)
		assert.Contains(t, off, `APT::Periodic::Unattended-Upgrade "0";`)
		assert.Contains(t, off, `APT::Periodic::Update-Package-Lists "0";`, "refreshing stays as the person had it")
		b, _ := os.ReadFile(aptAutoFile)
		t.Logf("our file:\n%s", b)
		waitReverted(c, st.ChangeId)
		after := aptDump(t)
		t.Logf("after undo:\n%s", after)
		assert.Equal(t, before, after)
		_, statErr := os.Stat(aptAutoFile)
		assert.True(t, os.IsNotExist(statErr))
		assert.NotContains(t, realTimerLog(t), "systemctl disable", "the timers were never switched off")
	})

	t.Run("on when the timers are already on, then undo leaves them on", func(t *testing.T) {
		reset()
		require.NoError(t, os.WriteFile(conf+"20auto-upgrades", []byte("APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"0\";\n"), 0o644))
		realTimers(t, true)
		c := newChanges(t)
		before := aptDump(t)
		t.Logf("before:\n%s", before)
		p, err := securityChange{}.plan(ctx, e, autoUpdates("yes"))
		require.NoError(t, err)
		t.Logf("plan: %s -> %s refused=%q", p.Before, p.After, p.Refused)
		// apt is off in the files but the timers are on: the view says off, so on is offered.
		require.Empty(t, p.Refused)
		st, err := c.apply(ctx, e, autoUpdates("yes"), 5)
		require.NoError(t, err)
		on := aptDump(t)
		t.Logf("after on:\n%s", on)
		assert.Contains(t, on, `APT::Periodic::Unattended-Upgrade "1";`)
		assert.NotContains(t, realTimerLog(t), "systemctl enable", "timers that were already on are not touched")
		waitReverted(c, st.ChangeId)
		after := aptDump(t)
		t.Logf("after undo:\n%s", after)
		assert.Equal(t, before, after)
		assert.NotContains(t, realTimerLog(t), "systemctl disable", "an undo does not switch off timers that were on before")
		for _, u := range aptTimers {
			_, err := os.Stat("/tmp/timerstate/" + u)
			assert.NoError(t, err, u)
		}
	})

	t.Run("on when the timers are off enables them and undo disables them again", func(t *testing.T) {
		reset()
		require.NoError(t, os.WriteFile(conf+"20auto-upgrades", []byte("APT::Periodic::Unattended-Upgrade \"0\";\n"), 0o644))
		realTimers(t, false)
		c := newChanges(t)
		st, err := c.apply(ctx, e, autoUpdates("yes"), 5)
		require.NoError(t, err)
		on := aptDump(t)
		t.Logf("after on:\n%s", on)
		assert.Contains(t, on, `Update-Package-Lists "1"`)
		_, err = os.Stat("/tmp/timerstate/apt-daily-upgrade.timer")
		assert.NoError(t, err)
		waitReverted(c, st.ChangeId)
		_, err = os.Stat("/tmp/timerstate/apt-daily-upgrade.timer")
		assert.True(t, os.IsNotExist(err))
		t.Logf("systemctl calls:\n%s", realTimerLog(t))
	})

	t.Run("apt's own reading: nested form, comment and a skipped file", func(t *testing.T) {
		reset()
		realTimers(t, true)
		require.NoError(t, os.WriteFile(conf+"20auto-upgrades", []byte("APT::Periodic::Unattended-Upgrade \"1\";\n"), 0o644))
		require.NoError(t, os.WriteFile(conf+"30nested", []byte("APT { Periodic { Unattended-Upgrade \"0\"; }; };\n"), 0o644))
		a := securityAutoUpdates(ctx, e)
		t.Logf("nested form: enabled=%v known=%v (%s)", a.Enabled, a.Known, a.Detail)
		assert.True(t, a.Known)
		assert.False(t, a.Enabled, "the nested setting is the last one")
		require.NoError(t, os.Remove(conf+"30nested"))
		require.NoError(t, os.WriteFile(conf+"31comment", []byte("// APT::Periodic::Unattended-Upgrade \"0\";\n/* APT::Periodic::Unattended-Upgrade \"0\"; */\n"), 0o644))
		require.NoError(t, os.WriteFile(conf+"20auto-upgrades.disabled", []byte("APT::Periodic::Unattended-Upgrade \"0\";\n"), 0o644))
		a = securityAutoUpdates(ctx, e)
		t.Logf("comments and .disabled: enabled=%v known=%v (%s) installs=%s origins=%v", a.Enabled, a.Known, a.Detail, a.Installs, a.Origins)
		assert.True(t, a.Enabled, "a commented line and a .disabled file change nothing")
		assert.NotEmpty(t, a.Origins)
	})

	t.Run("a file of the same name the person wrote is left alone", func(t *testing.T) {
		reset()
		realTimers(t, true)
		require.NoError(t, os.WriteFile(aptAutoFile, []byte("APT::Periodic::Unattended-Upgrade \"1\";\n"), 0o644))
		p, err := securityChange{}.plan(ctx, e, autoUpdates("no"))
		require.NoError(t, err)
		t.Logf("refused: %s", p.Refused)
		assert.Contains(t, p.Refused, "not written by Pi Controller")
	})

	t.Run("no apt-config means could not tell", func(t *testing.T) {
		reset()
		realTimers(t, true)
		old := os.Getenv("PATH")
		t.Setenv("PATH", "/nonexistent")
		a := securityAutoUpdates(ctx, realSysEnv())
		t.Setenv("PATH", old)
		t.Logf("known=%v detail=%s", a.Known, a.Detail)
		assert.False(t, a.Known)
	})
}
