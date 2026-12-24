package services

import (
	"strings"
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

type refusingReplicator struct{ err error }

func (r refusingReplicator) Replicate(replicated.Command) error { return r.err }

// A node that has joined the fleet's log but is not admitted yet has no leader.
// Start-up must not stop on that: the cutoff arrives with the replicated state.
func TestLegacyCutoffWaitsForAnUnadmittedNode(t *testing.T) {
	f := newK3sFixture(t)
	pins := NewAgentPins(f.db)
	pins.SetReplicator(refusingReplicator{err: replicated.ErrNotLeader{}})
	require.NoError(t, pins.MarkLegacyCutoff())

	pins.SetReplicator(refusingReplicator{err: replicated.ErrNotLeader{Leader: "10.0.0.1:7947"}})
	assert.Error(t, pins.MarkLegacyCutoff(), "a follower with a known leader is a real failure")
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
