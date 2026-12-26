package services

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestAgentPinsRoundTrip(t *testing.T) {
	f := newK3sFixture(t)
	pins := NewAgentPins(f.db)

	_, ok := pins.Pin(3)
	assert.False(t, ok)

	require.NoError(t, pins.SetPin(3, strings.ToUpper(strings.Repeat("ab", 32))))
	got, ok := pins.Pin(3)
	require.True(t, ok)
	assert.Equal(t, strings.Repeat("ab", 32), got, "stored lower-case")

	assert.Error(t, pins.SetPin(3, "short"))
	require.NoError(t, pins.Forget(3))
	_, ok = pins.Pin(3)
	assert.False(t, ok)
}

func TestLegacyCutoff(t *testing.T) {
	t.Run("a fresh install has no legacy nodes", func(t *testing.T) {
		f := newK3sFixture(t)
		pins := NewAgentPins(f.db)
		require.NoError(t, pins.MarkLegacyCutoff())
		old := models.Node{CreatedAt: time.Now().Add(-time.Hour)}
		assert.False(t, pins.IsLegacy(&old))
		// nodes that join later never count, even after another start
		require.NoError(t, f.db.DB().Create(&models.Node{Name: "a", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:01"}).Error)
		require.NoError(t, pins.MarkLegacyCutoff())
		assert.False(t, pins.IsLegacy(&old))
	})
	t.Run("an upgraded install marks only the nodes it already had", func(t *testing.T) {
		f := newK3sFixture(t)
		f.addNode(t, "existing", "10.0.0.5", "02:00:00:00:00:05")
		pins := NewAgentPins(f.db)
		require.NoError(t, pins.MarkLegacyCutoff())
		assert.True(t, pins.IsLegacy(&models.Node{CreatedAt: time.Now().Add(-time.Hour)}))
		assert.False(t, pins.IsLegacy(&models.Node{CreatedAt: time.Now().Add(time.Hour)}))
		assert.False(t, pins.IsLegacy(&models.Node{}), "an unknown creation time is not legacy")
		// a second start keeps the first cutoff
		require.NoError(t, pins.MarkLegacyCutoff())
		assert.False(t, pins.IsLegacy(&models.Node{CreatedAt: time.Now().Add(time.Hour)}))
	})
}

// A node registered before nodes had tokens keeps being sent the shared token after the controller has reached it over
// TLS and recorded a pin; IsLegacy (which allows plaintext) stops being true then, but the token rule must not.
func TestSharedTokenRuleIgnoresPins(t *testing.T) {
	f := newK3sFixture(t)
	f.addNode(t, "existing", "10.0.0.5", "02:00:00:00:00:05")
	pins := NewAgentPins(f.db)
	require.NoError(t, pins.MarkLegacyCutoff())

	old := &models.Node{CreatedAt: time.Now().Add(-time.Hour)}
	old.ID = 41
	assert.True(t, pins.UsesSharedToken(old))
	assert.True(t, pins.IsLegacy(old))

	require.NoError(t, pins.SetPin(old.ID, strings.Repeat("cd", 32)))
	assert.False(t, pins.IsLegacy(old), "reached over TLS: plaintext is no longer allowed")
	assert.True(t, pins.UsesSharedToken(old), "but its token must not change")

	assert.False(t, pins.UsesSharedToken(&models.Node{CreatedAt: time.Now().Add(time.Hour)}), "added after the cutoff")
	assert.False(t, pins.UsesSharedToken(&models.Node{CreatedAt: time.Now().Add(-time.Hour), TLSOnly: true}), "joined with its own token")
	assert.False(t, pins.UsesSharedToken(&models.Node{}), "an unknown creation time is not old")
}

type refusingReplicator struct{ err error }

func (r refusingReplicator) Replicate(replicated.Command) error { return r.err }

type noteLog struct {
	mu    sync.Mutex
	lines []string
}

func (n *noteLog) add(level, msg string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lines = append(n.lines, level+": "+msg)
}

func (n *noteLog) has(prefix string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, l := range n.lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// With no leader at start-up (a fleet starting together, or a node not admitted
// yet) the cutoff is not lost: it is kept trying in the background until it is
// recorded, and it is the moment of this start, so nodes registered in between
// are not mistaken for old ones.
func TestLegacyCutoffIsRecordedOnceThereIsALeader(t *testing.T) {
	old := legacyCutoffRetry
	legacyCutoffRetry = 10 * time.Millisecond
	t.Cleanup(func() { legacyCutoffRetry = old })

	t.Run("a fresh node records none", func(t *testing.T) {
		f := newK3sFixture(t)
		pins := NewAgentPins(f.db)
		notes := &noteLog{}
		pins.SetNotify(notes.add)
		t.Cleanup(pins.Close)
		leader := &toggleReplicator{err: replicated.ErrNotLeader{}}
		pins.SetReplicator(leader)

		require.NoError(t, pins.MarkLegacyCutoff())
		assert.True(t, notes.has("warn:"), "it says the cutoff is not recorded")
		_, recorded := settingValue(t, f.db, legacyCutoffKey)
		assert.False(t, recorded)
		assert.False(t, pins.IsLegacy(&models.Node{CreatedAt: time.Now().Add(-time.Hour)}), "plaintext stays closed meanwhile")

		leader.allow(f.db)
		require.Eventually(t, func() bool { v, ok := settingValue(t, f.db, legacyCutoffKey); return ok && v == "none" }, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool { return notes.has("info:") }, 5*time.Second, 10*time.Millisecond)
	})
	t.Run("a node registered meanwhile is not legacy, an older one is", func(t *testing.T) {
		f := newK3sFixture(t)
		f.addNode(t, "existing", "10.0.0.5", "02:00:00:00:00:05")
		pins := NewAgentPins(f.db)
		t.Cleanup(pins.Close)
		leader := &toggleReplicator{err: replicated.ErrNotLeader{}}
		pins.SetReplicator(leader)
		require.NoError(t, pins.MarkLegacyCutoff())

		time.Sleep(50 * time.Millisecond)
		later := models.Node{CreatedAt: time.Now()}
		leader.allow(f.db)
		require.Eventually(t, func() bool { _, ok := settingValue(t, f.db, legacyCutoffKey); return ok }, 5*time.Second, 10*time.Millisecond)
		assert.True(t, pins.IsLegacy(&models.Node{CreatedAt: time.Now().Add(-time.Hour)}), "the node that was there is still legacy")
		assert.False(t, pins.IsLegacy(&later), "a node registered after the start is not")
	})
	t.Run("a value that arrives through replication is not overwritten", func(t *testing.T) {
		f := newK3sFixture(t)
		f.addNode(t, "existing", "10.0.0.5", "02:00:00:00:00:05")
		pins := NewAgentPins(f.db)
		t.Cleanup(pins.Close)
		leader := &toggleReplicator{err: replicated.ErrNotLeader{}}
		pins.SetReplicator(leader)
		require.NoError(t, pins.MarkLegacyCutoff())
		require.NoError(t, putSetting(f.db.DB(), nil, legacyCutoffKey, "2020-01-01T00:00:00Z"))
		leader.allow(f.db)
		time.Sleep(100 * time.Millisecond)
		v, _ := settingValue(t, f.db, legacyCutoffKey)
		assert.Equal(t, "2020-01-01T00:00:00Z", v)
	})
	t.Run("close stops it", func(t *testing.T) {
		f := newK3sFixture(t)
		pins := NewAgentPins(f.db)
		leader := &toggleReplicator{err: replicated.ErrNotLeader{}}
		pins.SetReplicator(leader)
		require.NoError(t, pins.MarkLegacyCutoff())
		pins.Close()
		leader.allow(f.db)
		time.Sleep(100 * time.Millisecond)
		_, recorded := settingValue(t, f.db, legacyCutoffKey)
		assert.False(t, recorded, "a stopped retry writes nothing")
	})
	t.Run("a follower with a known leader is a real failure", func(t *testing.T) {
		f := newK3sFixture(t)
		pins := NewAgentPins(f.db)
		pins.SetReplicator(refusingReplicator{err: replicated.ErrNotLeader{Leader: "10.0.0.1:7947"}})
		assert.Error(t, pins.MarkLegacyCutoff())
	})
}

func addPinNode(t *testing.T, f *k3sFixture, id uint, mac string) {
	t.Helper()
	require.NoError(t, f.db.DB().Create(&models.Node{
		ID: id, Name: mac, IPAddress: "10.0.0." + string(rune('0'+id)), MACAddress: mac,
	}).Error)
}

func pinSetting(t *testing.T, f *k3sFixture, key string) (string, bool) {
	t.Helper()
	var s models.Setting
	require.NoError(t, f.db.DB().Where("key = ?", key).Limit(1).Find(&s).Error)
	return s.Value, s.Key != ""
}

func TestAPinIsNamedByTheNodesMACAddress(t *testing.T) {
	f := newK3sFixture(t)
	pins := NewAgentPins(f.db)
	addPinNode(t, f, 7, "02:00:00:00:00:07")
	fp := strings.Repeat("cd", 32)

	require.NoError(t, pins.SetPin(7, fp))

	v, ok := pinSetting(t, f, "agent.pin.02:00:00:00:00:07")
	require.True(t, ok, "the pin is stored under the MAC address, not the local ID")
	assert.Equal(t, fp, v)
	_, ok = pinSetting(t, f, "agent.pin.7")
	assert.False(t, ok)
	_, ok = pinSetting(t, f, "agent.hadpin.02:00:00:00:00:07")
	assert.True(t, ok)
}

// Fleet members number the same node differently; the pin must follow the node.
func TestTwoFleetMembersAgreeOnAPinWhateverTheLocalIDs(t *testing.T) {
	a, b := newK3sFixture(t), newK3sFixture(t)
	addPinNode(t, a, 2, "02:00:00:00:00:09")
	addPinNode(t, b, 5, "02:00:00:00:00:09")
	fp := strings.Repeat("12", 32)

	require.NoError(t, NewAgentPins(a.db).SetPin(2, fp))
	key := "agent.pin.02:00:00:00:00:09"
	va, _ := pinSetting(t, a, key)
	require.NoError(t, b.db.DB().Create(&models.Setting{Key: key, Value: va}).Error) // as replication would

	got, ok := NewAgentPins(b.db).Pin(5)
	require.True(t, ok)
	assert.Equal(t, fp, got)
}

func TestPinsKeyedByLocalIDMoveToTheMACAddressWithoutLoss(t *testing.T) {
	f := newK3sFixture(t)
	addPinNode(t, f, 3, "02:00:00:00:00:03")
	addPinNode(t, f, 4, "02:00:00:00:00:04")
	fp3, fp4 := strings.Repeat("33", 32), strings.Repeat("44", 32)
	for _, s := range []models.Setting{
		{Key: "agent.pin.3", Value: fp3}, {Key: "agent.hadpin.3", Value: "1"},
		{Key: "agent.pin.4", Value: fp4},
		{Key: "agent.pin.99", Value: strings.Repeat("99", 32)}, // its node is gone
	} {
		require.NoError(t, f.db.DB().Create(&s).Error)
	}
	pins := NewAgentPins(f.db)
	require.NoError(t, pins.MigrateKeys())

	got, ok := pins.Pin(3)
	require.True(t, ok)
	assert.Equal(t, fp3, got)
	got, ok = pins.Pin(4)
	require.True(t, ok)
	assert.Equal(t, fp4, got)
	assert.True(t, pins.hasHadPin(3), "the had-pin marker moved too")
	_, ok = pinSetting(t, f, "agent.pin.3")
	assert.False(t, ok, "the old key is gone")
	_, ok = pinSetting(t, f, "agent.pin.99")
	assert.True(t, ok, "a key whose node is unknown is left alone")

	require.NoError(t, pins.MigrateKeys(), "running it again changes nothing")
	got, _ = pins.Pin(3)
	assert.Equal(t, fp3, got)
}

func TestMigrationKeepsAPinAlreadyUnderTheMACKey(t *testing.T) {
	f := newK3sFixture(t)
	addPinNode(t, f, 3, "02:00:00:00:00:03")
	newer, older := strings.Repeat("aa", 32), strings.Repeat("bb", 32)
	require.NoError(t, f.db.DB().Create(&models.Setting{Key: "agent.pin.02:00:00:00:00:03", Value: newer}).Error)
	require.NoError(t, f.db.DB().Create(&models.Setting{Key: "agent.pin.3", Value: older}).Error)
	pins := NewAgentPins(f.db)
	require.NoError(t, pins.MigrateKeys())
	got, _ := pins.Pin(3)
	assert.Equal(t, newer, got)
}
