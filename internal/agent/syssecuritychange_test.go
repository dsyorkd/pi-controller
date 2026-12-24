package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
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
	e := fakeEnv(t, []string{"systemctl", "apt-config"}, nil)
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
		if name == "apt-config" {
			return aptConfigDouble(e.fs.root), nil
		}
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

// aptConfigDouble stands in for apt-config dump: the files in name order, the last setting wins. The real tool
// is exercised in TestRealAutomaticUpdates.
func aptConfigDouble(root string) []byte {
	ents, _ := os.ReadDir(filepath.Join(root, "etc/apt/apt.conf.d"))
	vals := map[string]string{}
	re := regexp.MustCompile(`(?m)^\s*(APT::Periodic::(?:Unattended-Upgrade|Update-Package-Lists))\s+"(\d+)"`)
	for _, ent := range ents {
		b, _ := os.ReadFile(filepath.Join(root, "etc/apt/apt.conf.d", ent.Name()))
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			vals[m[1]] = m[2]
		}
	}
	out := "APT::Architecture \"amd64\";\n"
	for k, v := range vals {
		out += k + " \"" + v + "\";\n"
	}
	return []byte(out)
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
	assert.Equal(t, "enabled", state["dnf-automatic-notifyonly.timer"], "off never switches off a notify-only timer")
	state["dnf-automatic-download.timer"] = "enabled"
	state["dnf-automatic-install.timer"] = "enabled"
	_, err = newChanges(t).apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	assert.Equal(t, "enabled", state["dnf-automatic-download.timer"])
}

func TestDnfOffAlsoSwitchesOffThePlainTimerWhenItInstalls(t *testing.T) {
	e, state, _ := timerEnv(t, dnfTimers...)
	writeFile(t, e.fs.root, "etc/dnf/automatic.conf", "[commands]\nupgrade_type = security\napply_updates = yes\n")
	state["dnf-automatic.timer"], state["dnf-automatic-notifyonly.timer"] = "enabled", "enabled"
	a := securityAutoUpdates(context.Background(), e)
	assert.True(t, a.Enabled)
	assert.Equal(t, "security", a.Installs)
	_, err := newChanges(t).apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	assert.Equal(t, "disabled", state["dnf-automatic.timer"])
	assert.Equal(t, "enabled", state["dnf-automatic-notifyonly.timer"])
}

func TestTheNodeSaysWhatDnfAutomaticWillInstall(t *testing.T) {
	e, _, _ := timerEnv(t, dnfTimers...)
	writeFile(t, e.fs.root, "etc/dnf/automatic.conf", "[commands]\nupgrade_type = default\n")
	a := securityAutoUpdates(context.Background(), e)
	assert.Equal(t, "all", a.Installs)
	assert.Contains(t, a.Detail, "upgrade_type = default")
	writeFile(t, e.fs.root, "etc/dnf/automatic.conf", "[commands]\nupgrade_type = weird\n")
	assert.Equal(t, "unknown", securityAutoUpdates(context.Background(), e).Installs)
}

func TestTheAptReadingComesFromAptConfigAndSaysCouldNotTellWhenItFails(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"] = "enabled"
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/99zz-mine", "APT::Periodic::Unattended-Upgrade \"0\";\n")
	a := securityAutoUpdates(context.Background(), e)
	assert.True(t, a.Known)
	assert.False(t, a.Enabled, "a later file wins")

	// apt-config fails or is missing: no guess.
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "apt-config" {
			return nil, os.ErrPermission
		}
		return []byte("enabled\n"), nil
	}
	a = securityAutoUpdates(context.Background(), e)
	assert.False(t, a.Known)
	assert.Contains(t, a.Detail, "apt-config dump failed")
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("no"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "could not say")
	e.has = func(b string) bool { return b == "systemctl" }
	assert.False(t, securityAutoUpdates(context.Background(), e).Known)
}

func TestTheNodeSaysWhichOriginsAptWillInstallFrom(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"] = "enabled"
	dump := "APT::Periodic::Unattended-Upgrade \"1\";\nUnattended-Upgrade::Allowed-Origins:: \"${distro_id}:${distro_codename}-security\";\nUnattended-Upgrade::Allowed-Origins:: \"${distro_id}ESM:${distro_codename}\";\n"
	base := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "apt-config" {
			return []byte(dump), nil
		}
		return base(ctx, name, args...)
	}
	a := securityAutoUpdates(context.Background(), e)
	assert.Equal(t, "listed", a.Installs, "an ESM origin is not named security")
	assert.Len(t, a.Origins, 2)
	dump = "APT::Periodic::Unattended-Upgrade \"1\";\nUnattended-Upgrade::Allowed-Origins:: \"${distro_id}:${distro_codename}-security\";\n"
	assert.Equal(t, "security", securityAutoUpdates(context.Background(), e).Installs)
	dump = "APT::Periodic::Unattended-Upgrade \"1\";\n"
	assert.Equal(t, "unknown", securityAutoUpdates(context.Background(), e).Installs)
}

func TestTurningUpdatesOffDoesNotTouchPackageListRefreshingAndTurningOnSetsBoth(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"] = "enabled"
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/20auto-upgrades", "APT::Periodic::Update-Package-Lists \"0\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	assert.NotContains(t, string(b), "Update-Package-Lists")
	assert.Contains(t, string(aptConfigDouble(e.fs.root)), `Update-Package-Lists "0"`, "the person's refreshing setting is unchanged")
	_, err = c.confirm(e, st.ChangeId)
	require.NoError(t, err)
	_, err = c.apply(context.Background(), e, autoUpdates("yes"), 60)
	require.NoError(t, err)
	b, _ = os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	assert.Contains(t, string(b), `Update-Package-Lists "1"`)
}

func TestAFileOfTheSameNameThePersonWroteIsNeverOverwritten(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"] = "enabled"
	mine := "// my own settings\nAPT::Periodic::Unattended-Upgrade \"1\";\n"
	writeFile(t, e.fs.root, strings.TrimPrefix(aptAutoFile, "/"), mine)
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("no"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "was not written by Pi Controller")
	// Even when a plan was skipped, the change itself refuses and leaves the file as it was.
	_, err = newChanges(t).apply(context.Background(), e, autoUpdates("no"), 60)
	require.Error(t, err)
	b, _ := os.ReadFile(filepath.Join(e.fs.root, strings.TrimPrefix(aptAutoFile, "/")))
	assert.Equal(t, mine, string(b))
}

func TestOurOwnFileIsReplacedWhenTurningUpdatesBackOn(t *testing.T) {
	e, state := aptNode(t, "1")
	state["apt-daily-upgrade.timer"] = "enabled"
	c := newChanges(t)
	_, err := c.apply(context.Background(), e, autoUpdates("no"), 60)
	require.NoError(t, err)
	p, err := securityChange{}.plan(context.Background(), e, autoUpdates("yes"))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}
