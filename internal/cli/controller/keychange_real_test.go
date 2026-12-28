package controller

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// keyGroup is three real members that share a signing key through the fleet, each with its own AuthManager and file.
type keyGroup struct {
	ms  []*rotMember
	key []byte
}

func (g *keyGroup) leader() *rotMember { return leaderRot(g.ms) }

func (m *rotMember) auth() *middleware.AuthManager { return m.shared.auth }

func newKeyGroup(t *testing.T, basePort int) *keyGroup {
	t.Helper()
	ms := newRotationGroup(t, basePort)
	g := &keyGroup{ms: ms, key: []byte(strings.Repeat("k", 64))}
	for _, m := range ms {
		auth, err := middleware.NewAuthManager(&middleware.AuthConfig{JWTSecret: g.key, AccessTokenExpiry: time.Minute,
			RefreshTokenExpiry: time.Hour, RequireHTTPS: false}, logger.Default())
		require.NoError(t, err)
		m.shared.auth, m.shared.jwtPath = auth, filepathIn(t, "jwt.secret")
		require.NoError(t, os.WriteFile(m.shared.jwtPath, g.key, 0o600))
		box, err := fleetSecretBox(m.secretFile)
		require.NoError(t, err)
		m.shared.box = box
		m.shared.attachKeychange(nil)
	}
	require.NoError(t, g.leader().shared.publish(settingSharedJWT, g.leader().shared.jwtPath))
	for _, m := range ms {
		m := m
		require.Eventually(t, func() bool { return m.hasSetting(settingSharedJWT) }, 20*time.Second, 50*time.Millisecond)
	}
	return g
}

func filepathIn(t *testing.T, name string) string { return t.TempDir() + "/" + name }

func (m *rotMember) hasSetting(key string) bool {
	var row models.Setting
	return m.db.DB().Where("key = ?", key).First(&row).Error == nil
}

// tick is what a controller does every few seconds: the engine's step, then the sync of the shared keys.
func (m *rotMember) tick(t *testing.T) {
	t.Helper()
	if err := m.shared.keys.Load().Step(); err != nil {
		t.Logf("%s: %v", m.id, err)
	}
	if err := m.shared.sync(settingSharedJWT, m.shared.jwtPath); err != nil {
		t.Logf("%s sync: %v", m.id, err)
	}
}

func (m *rotMember) keyRunning() bool { return m.shared.keychangeRunning() }

// sees says whether a token signed on one member is accepted on another.
func accepts(m *rotMember, token string) bool {
	_, err := m.auth().ValidateToken(token)
	return err == nil
}

func (g *keyGroup) anyRunning() bool {
	for _, m := range g.ms {
		if m.keyRunning() {
			return true
		}
	}
	return false
}

func (g *keyGroup) token(t *testing.T, m *rotMember) string {
	t.Helper()
	tok, err := m.auth().GenerateToken("u1", "admin", middleware.TokenTypeAccess)
	require.NoError(t, err)
	return tok
}

// runUntilDone ticks every member until the record is gone everywhere. check runs after every round.
func (g *keyGroup) runUntilDone(t *testing.T, before func(round int), check func()) {
	t.Helper()
	round := 0
	require.Eventually(t, func() bool {
		round++
		if before != nil {
			before(round)
		}
		for _, m := range g.ms {
			m.tick(t)
		}
		running := true
		for _, m := range g.ms {
			running = running && m.keyRunning()
		}
		if running { // once a member has seen the end, the old key is gone there on purpose
			check()
		}
		return !running && !g.anyRunning()
	}, 90*time.Second, 100*time.Millisecond, "the change finishes on every member")
	for i := 0; i < 3; i++ { // one more round so every member settles on the fleet's key
		for _, m := range g.ms {
			m.tick(t)
		}
	}
}

func TestTheSigningKeyChangesOnARealGroupAndMembersNeverRefuseEachOther(t *testing.T) {
	g := newKeyGroup(t, 19640)
	old := g.token(t, g.ms[1])
	for _, m := range g.ms {
		require.True(t, accepts(m, old), "%s accepts the token before anything changes", m.id)
	}
	require.NoError(t, g.leader().shared.keys.Load().Start(keychange.StartOptions{}))

	switched := false
	g.runUntilDone(t, func(round int) {
		// A member that restarts in the middle of the switch comes back with the key from its file only.
		if st, _ := g.leader().shared.keys.Load().Status(); st.Phase == keychange.PhaseSwitch && !switched {
			switched = true
			g.ms[2].auth().SetKeys(g.key)
		}
	}, func() {
		for _, m := range g.ms {
			assert.True(t, accepts(m, old), "%s must still accept a token made before the change while it runs", m.id)
		}
	})
	require.True(t, switched, "the change went through the switch")

	fresh := g.token(t, g.ms[0])
	var want []byte
	for _, m := range g.ms {
		have, err := os.ReadFile(m.shared.jwtPath)
		require.NoError(t, err)
		if want == nil {
			want = have
		}
		assert.Equal(t, string(want), string(have), "%s holds the fleet's new key", m.id)
		assert.NotEqual(t, string(g.key), string(have), "%s no longer holds the old key", m.id)
		assert.True(t, accepts(m, fresh), "%s accepts a sign-in made with the new key", m.id)
		assert.False(t, accepts(m, old), "%s must refuse a token under the retired key", m.id)
		_, err = os.Stat(m.shared.jwtPath + ".next")
		assert.True(t, os.IsNotExist(err), "%s keeps no extra key file", m.id)
		assert.False(t, m.hasSetting(replicated.NextSigningKey), "the shared copy of the new key is gone")
		sign, also := m.auth().Keys()
		assert.Equal(t, string(want), string(sign))
		assert.Empty(t, also)
	}
}

func TestTheSigningKeyChangedNowDropsTheOldKeyAtTheSwitch(t *testing.T) {
	g := newKeyGroup(t, 19700)
	old := g.token(t, g.ms[0])
	require.NoError(t, g.leader().shared.keys.Load().Start(keychange.StartOptions{Now: true}))
	g.runUntilDone(t, nil, func() {})
	for _, m := range g.ms {
		assert.False(t, accepts(m, old), "%s must refuse a token under the key that was dropped", m.id)
		assert.True(t, accepts(m, g.token(t, m)), m.id)
	}
}

func TestAnAbortedSigningKeyChangeLeavesEveryMemberOnTheOldKey(t *testing.T) {
	g := newKeyGroup(t, 19760)
	old := g.token(t, g.ms[0])
	eng := g.leader().shared.keys.Load()
	require.NoError(t, eng.Start(keychange.StartOptions{}))
	for _, m := range g.ms {
		if m != g.leader() {
			m.tick(t) // the others have accepted the new key; the leader has not yet moved on
		}
	}
	require.NoError(t, eng.Abort())
	require.Eventually(t, func() bool {
		for _, m := range g.ms {
			m.tick(t)
		}
		for _, m := range g.ms {
			if m.keyRunning() || m.hasSetting(replicated.NextSigningKey) {
				return false
			}
			if _, also := m.auth().Keys(); len(also) > 0 {
				return false
			}
		}
		return true
	}, 60*time.Second, 100*time.Millisecond)
	for _, m := range g.ms {
		assert.True(t, accepts(m, old), m.id)
		have, err := os.ReadFile(m.shared.jwtPath)
		require.NoError(t, err)
		assert.Equal(t, string(g.key), string(have))
		_, err = os.Stat(m.shared.jwtPath + ".next")
		assert.True(t, os.IsNotExist(err), "the abandoned key file is removed")
	}
}

func TestAKeyChangeWaitsWhileANodeRemovedAsCompromisedHasNotBeenFollowedByANewFleetSecret(t *testing.T) {
	g := newKeyGroup(t, 19820)
	l := g.leader()
	require.NoError(t, compromisedMarker{s: l.shared, secretFile: l.secretFile}.MarkCompromised("pi-lost"))
	require.Eventually(t, func() bool { return l.hasSetting(replicated.CompromisedPrefix + "pi-lost") }, 20*time.Second, 50*time.Millisecond)
	err := l.shared.keys.Load().Start(keychange.StartOptions{Now: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pi-lost")
	assert.Contains(t, err.Error(), "fleet secret")
	assert.False(t, l.keyRunning(), "nothing was started")
	assert.False(t, l.hasSetting(replicated.NextSigningKey), "no key was made")
}
