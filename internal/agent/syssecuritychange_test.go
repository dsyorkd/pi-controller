package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func autoUpdates(on string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "security", SecurityAction: "auto_updates", SecurityEnabled: on}
}

// timerEnv is a node whose systemctl remembers which timers are enabled.
func timerEnv(t *testing.T, units ...string) (sysEnv, map[string]string, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{"systemctl"}, nil)
	var mu sync.Mutex
	state := map[string]string{}
	for _, u := range units {
		state[u] = "disabled"
	}
	var log []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, name+" "+strings.Join(args, " "))
		if name != "systemctl" {
			return nil, os.ErrNotExist
		}
		switch args[0] {
		case "is-enabled":
			if s, ok := state[args[1]]; ok {
				return []byte(s + "\n"), nil
			}
			return []byte("not-found\n"), os.ErrNotExist
		case "enable":
			state[args[len(args)-1]] = "enabled"
		case "disable":
			state[args[len(args)-1]] = "disabled"
		}
		return nil, nil
	}
	return e, state, &log
}

func aptNode(t *testing.T, distroValue string) (sysEnv, map[string]string) {
	e, state, _ := timerEnv(t, "apt-daily.timer", "apt-daily-upgrade.timer")
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/50unattended-upgrades", "x")
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/20auto-upgrades", "APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \""+distroValue+"\";\n")
	return e, state
}

func TestTurningAutomaticUpdatesOnWritesOneFileEnablesTheTimersAndIsPutBack(t *testing.T) {
	e, state := aptNode(t, "0")
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("yes"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "off", p.Before)
	assert.Equal(t, "on", p.After)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, autoUpdates("yes"), 1)
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	require.NoError(t, err)
	assert.Contains(t, string(b), `Unattended-Upgrade "1"`)
	assert.Equal(t, "enabled", state["apt-daily-upgrade.timer"])
	d, _ := os.ReadFile(filepath.Join(e.fs.root, "etc/apt/apt.conf.d/20auto-upgrades"))
	assert.Contains(t, string(d), `Unattended-Upgrade "0"`, "the distribution's file is never edited")
	require.NoError(t, securityChange{}.verify(context.Background(), e, autoUpdates("yes")))
	// Nobody confirms: everything goes back.
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, err = os.Stat(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	assert.True(t, os.IsNotExist(err))
	assert.Equal(t, "disabled", state["apt-daily-upgrade.timer"])
	assert.Equal(t, "disabled", state["apt-daily.timer"])
}

func TestTurningThemOffLeavesTheAptTimersAlone(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"], state["apt-daily.timer"] = "enabled", "enabled"
	_, err := newChanges(t).apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	assert.Contains(t, string(b), `Unattended-Upgrade "0"`)
	assert.Equal(t, "enabled", state["apt-daily.timer"], "apt needs it to refresh its lists")
	require.NoError(t, securityChange{}.verify(context.Background(), e, autoUpdates("no")))
	assert.False(t, securityAutoUpdates(context.Background(), e).Enabled)
}

func TestAutomaticUpdatesAreRefusedWhenNothingIsInstalledOrAlreadyAsAsked(t *testing.T) {
	e, _, _ := timerEnv(t)
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("yes"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "Install it from the Updates section")
	a, st := aptNode(t, "1")
	st["apt-daily-upgrade.timer"] = "enabled"
	p, _ = securityChange{}.plan(context.Background(), a, autoUpdates("yes"))
	assert.Contains(t, p.Refused, "already on")
	for _, bad := range []*pb.SystemChange{{Kind: "security", SecurityAction: "x", SecurityEnabled: "yes"}, {Kind: "security", SecurityAction: "auto_updates", SecurityEnabled: "maybe"}} {
		_, err := securityChange{}.plan(context.Background(), a, bad)
		assert.Error(t, err)
	}
}

func TestDnfAutomaticOnlyCountsATimerThatInstalls(t *testing.T) {
	e, state, _ := timerEnv(t, dnfTimers...)
	writeFile(t, e.fs.root, "etc/dnf/automatic.conf", "[commands]\nupgrade_type = default\napply_updates = no\n")
	state["dnf-automatic-notifyonly.timer"] = "enabled"
	assert.False(t, securityAutoUpdates(context.Background(), e).Enabled, "notify-only never installs")
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("yes"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, "|"), "upgrade_type = security")
	_, err = newChanges(t).apply(context.Background(), e, autoUpdates("yes"), 60)
	require.NoError(t, err)
	assert.Equal(t, "enabled", state["dnf-automatic-install.timer"])
	require.NoError(t, securityChange{}.verify(context.Background(), e, autoUpdates("yes")))
	_, err = newChanges(t).apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	assert.Equal(t, "disabled", state["dnf-automatic-install.timer"])
	assert.Equal(t, "disabled", state["dnf-automatic-notifyonly.timer"])
}

func TestALaterAptFileWinsOverTheEarlierOne(t *testing.T) {
	e, _ := aptNode(t, "1")
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/99zz-mine", "APT::Periodic::Unattended-Upgrade \"0\";\n")
	on, ok := aptUnattendedOn(e)
	assert.True(t, ok)
	assert.False(t, on)
}
