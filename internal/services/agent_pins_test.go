package services

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
