package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// storedGroup is three real members that share secrets.key through the fleet. Each has its own database with a sealed
// agent token. The sealing box is process-wide, so each step of a member runs with that member's box installed.
type storedGroup struct {
	ms    []*rotMember
	boxes map[string]*services.SecretBox
	paths map[string]string
	key   []byte
}

const storedToken = "agent-token-of-"

func (g *storedGroup) leader() *rotMember { return leaderRot(g.ms) }

// as runs fn with this member's box installed.
func (g *storedGroup) as(m *rotMember, fn func()) {
	old := sealed.Swap(g.boxes[m.id])
	defer sealed.Swap(old)
	fn()
	// Taking over the fleet's key installs a new box; keep it as this member's.
	if b, ok := sealed.Installed().(*services.SecretBox); ok {
		g.boxes[m.id] = b
	}
}

func (g *storedGroup) tick(t *testing.T, m *rotMember) {
	g.as(m, func() {
		if err := m.shared.stored.Load().Step(); err != nil {
			t.Logf("%s: %v", m.id, err)
		}
		if err := m.shared.sync(settingSharedKey, m.shared.keyPath); err != nil {
			t.Logf("%s sync: %v", m.id, err)
		}
	})
}

func (g *storedGroup) reopen(t *testing.T, m *rotMember) {
	box, err := services.NewSecretBox(g.paths[m.id])
	require.NoError(t, err)
	g.boxes[m.id] = box
}

func newStoredGroup(t *testing.T, basePort int) *storedGroup {
	t.Helper()
	sealed.Use(nil)
	t.Cleanup(func() { sealed.Use(nil) })
	ms := newRotationGroup(t, basePort)
	g := &storedGroup{ms: ms, boxes: map[string]*services.SecretBox{}, paths: map[string]string{}, key: []byte(strings.Repeat("s", 32))}
	for _, m := range ms {
		g.paths[m.id] = filepath.Join(t.TempDir(), "secrets.key")
		require.NoError(t, os.WriteFile(g.paths[m.id], g.key, 0o600))
		g.reopen(t, m)
		m.shared.keyPath = g.paths[m.id]
		box, err := fleetSecretBox(m.secretFile)
		require.NoError(t, err)
		m.shared.box = box
		m.shared.attachKeychange(nil)
		path := g.paths[m.id]
		db := m.db.DB()
		m.shared.afterKeyAdopted = func() {
			if err := sealAfterAdoption(db, path, m.shared.log, time.Now()); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
		m.shared.sealedVersions = func() map[string]int {
			out := map[string]int{}
			for _, o := range ms {
				out[o.id] = sealed.ReadVersion
			}
			return out
		}
		g.as(m, func() {
			require.NoError(t, m.db.DB().Create(&models.Node{Name: m.id, IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:0" + m.id[len(m.id)-1:], AgentToken: storedToken + m.id}).Error)
			require.NoError(t, ensureSealCheck(m.db.DB()))
		})
	}
	require.NoError(t, g.leader().shared.publish(settingSharedKey, g.paths[g.leader().id]))
	for _, m := range ms {
		m := m
		require.Eventually(t, func() bool { return m.hasSetting(settingSharedKey) }, 20*time.Second, 50*time.Millisecond)
	}
	return g
}

func (g *storedGroup) anyRunning() bool {
	for _, m := range g.ms {
		if newStoredEnv(m.shared).running() {
			return true
		}
	}
	return false
}

// rowsOpen says whether every member can read its own sealed token.
func (g *storedGroup) rowsOpen(t *testing.T) {
	t.Helper()
	for _, m := range g.ms {
		g.as(m, func() {
			var n models.Node
			require.NoError(t, m.db.DB().Where("name = ?", m.id).First(&n).Error)
			assert.Equal(t, storedToken+m.id, n.AgentToken, "%s can read its agent token", m.id)
			_, err := sealed.Open("settings", sealCheckKey, 1, rawSetting(t, m, sealCheckKey))
			assert.NoError(t, err, "%s can open its key check", m.id)
		})
	}
}

func rawSetting(t *testing.T, m *rotMember, key string) string {
	t.Helper()
	var row models.Setting
	require.NoError(t, m.db.DB().Where("key = ?", key).First(&row).Error)
	return row.Value
}

func rawToken(t *testing.T, m *rotMember) string {
	t.Helper()
	var v string
	require.NoError(t, m.db.DB().Raw("SELECT agent_token FROM nodes WHERE name = ?", m.id).Scan(&v).Error)
	return v
}

func TestTheStoredSecretsKeyChangesOnARealGroupAndEveryRowIsSealedAgain(t *testing.T) {
	g := newStoredGroup(t, 19880)
	g.rowsOpen(t)
	for _, m := range g.ms {
		require.True(t, strings.HasPrefix(rawToken(t, m), sealed.Prefix), "starts sealed in the old format")
	}
	var err error
	g.as(g.leader(), func() { err = g.leader().shared.stored.Load().Start(keychange.StartOptions{}) })
	require.NoError(t, err)

	restarted := false
	require.Eventually(t, func() bool {
		for _, m := range g.ms {
			g.tick(t, m)
		}
		g.rowsOpen(t)
		// A member that restarts between the switch and the end finds both keys in its files.
		if st, _ := g.leader().shared.stored.Load().Status(); st.Phase == keychange.PhaseReseal && !restarted {
			restarted = true
			g.reopen(t, g.ms[2])
		}
		return !g.anyRunning()
	}, 120*time.Second, 100*time.Millisecond, "the change finishes on every member")
	require.True(t, restarted, "the change went through the reseal phase")
	for i := 0; i < 3; i++ {
		for _, m := range g.ms {
			g.tick(t, m)
		}
	}

	var newKey []byte
	for _, m := range g.ms {
		have, err := os.ReadFile(g.paths[m.id])
		require.NoError(t, err)
		if newKey == nil {
			newKey = have
		}
		assert.Equal(t, newKey, have, "%s holds the fleet's new key", m.id)
		assert.NotEqual(t, g.key, have)
		for _, suffix := range []string{".old", ".next"} {
			_, serr := os.Stat(g.paths[m.id] + suffix)
			assert.True(t, os.IsNotExist(serr), "%s keeps no %s file", m.id, suffix)
		}
		assert.True(t, strings.HasPrefix(rawToken(t, m), sealed.PrefixV2+services.KeyID(newKey)+":"), "%s: the row names the new key", m.id)
		assert.False(t, g.boxes[m.id].Holds(services.KeyID(g.key)), "%s no longer holds the old key", m.id)
		assert.False(t, m.hasSetting("fleet.secrets_key.next"))
		g.reopen(t, m) // a restart after the change reads only the new key
	}
	g.rowsOpen(t)
	shared := keychangeBase{s: g.ms[0].shared, kind: storedKind}
	got, err := shared.openShared(rawSetting(t, g.ms[0], settingSharedKey))
	require.NoError(t, err)
	assert.Equal(t, newKey, got, "the fleet's shared key is the new one")
}

func TestAnAbortedStoredKeyChangeLeavesEveryMemberOnTheOldKey(t *testing.T) {
	g := newStoredGroup(t, 19940)
	eng := g.leader().shared.stored.Load()
	var err error
	g.as(g.leader(), func() { err = eng.Start(keychange.StartOptions{}) })
	require.NoError(t, err)
	for _, m := range g.ms {
		if m != g.leader() {
			g.tick(t, m)
		}
	}
	g.as(g.leader(), func() { err = eng.Abort() })
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		for _, m := range g.ms {
			g.tick(t, m)
		}
		for _, m := range g.ms {
			_, serr := os.Stat(g.paths[m.id] + ".next")
			if newStoredEnv(m.shared).running() || m.hasSetting("fleet.secrets_key.next") || !os.IsNotExist(serr) {
				return false
			}
		}
		return true
	}, 60*time.Second, 100*time.Millisecond)
	for _, m := range g.ms {
		have, rerr := os.ReadFile(g.paths[m.id])
		require.NoError(t, rerr)
		assert.Equal(t, g.key, have)
		assert.True(t, strings.HasPrefix(rawToken(t, m), sealed.Prefix), "the rows were never touched")
	}
	g.rowsOpen(t)
}

func TestTheStoredKeyChangeWaitsForEveryMemberToReadTheNewFormat(t *testing.T) {
	g := newStoredGroup(t, 20000)
	l := g.leader()
	absent := g.ms[0].id
	if absent == l.id {
		absent = g.ms[1].id
	}
	l.shared.sealedVersions = func() map[string]int {
		out := map[string]int{}
		for _, o := range g.ms {
			if o.id != absent {
				out[o.id] = sealed.ReadVersion
			}
		}
		out[absent] = 1 // an older build reports no newer than 1
		return out
	}
	var err error
	g.as(l, func() { err = l.shared.stored.Load().Start(keychange.StartOptions{}) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), absent, "the member that cannot read it is named")
	assert.False(t, l.hasSetting("fleet.secrets_key.next"), "no key was made")

	l.shared.sealedVersions = func() map[string]int { return map[string]int{} } // nobody reports
	g.as(l, func() { err = l.shared.stored.Load().Start(keychange.StartOptions{}) })
	require.Error(t, err, "a member that reports nothing counts as not able")
}

func TestAMemberThatMissedAWholeStoredKeyChangeStillOpensItsRowsWhenItComesBack(t *testing.T) {
	g := newStoredGroup(t, 20060)
	l := g.leader()
	away := g.ms[0]
	if away == l {
		away = g.ms[1]
	}
	var err error
	g.as(l, func() { err = l.shared.stored.Load().Start(keychange.StartOptions{}) })
	require.NoError(t, err)
	g.as(l, func() { err = l.shared.stored.Load().Without(away.id) })
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		for _, m := range g.ms {
			if m != away {
				g.tick(t, m)
			}
		}
		return !newStoredEnv(l.shared).running()
	}, 120*time.Second, 100*time.Millisecond, "the change finishes without the member that is away")
	have, err := os.ReadFile(g.paths[away.id])
	require.NoError(t, err)
	require.Equal(t, g.key, have, "the member that was away still holds its own key")

	now, err := os.ReadFile(g.paths[l.id])
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		g.tick(t, away) // it comes back and takes over the fleet's key
		got, rerr := os.ReadFile(g.paths[away.id])
		_, serr := os.Stat(g.paths[away.id] + services.OldKeySuffix)
		return rerr == nil && string(got) == string(now) && os.IsNotExist(serr)
	}, 30*time.Second, 100*time.Millisecond, "it holds the fleet's key and has dropped its own once its rows are sealed again")
	assert.True(t, strings.HasPrefix(rawToken(t, away), sealed.PrefixV2+services.KeyID(now)+":"), "its rows are under the fleet's key")
	g.reopen(t, away)
	g.rowsOpen(t)
}
