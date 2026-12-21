package services

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// raftFixture is a one-node group over a real database.
func raftFixture(t *testing.T, addr string) (*storage.Database, Replicator) {
	t.Helper()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	n, err := replicated.Start(replicated.Config{
		ID: "a", Addr: addr, DataDir: filepath.Join(t.TempDir(), "raft"),
		Store: replicated.NewMultiStore(db.DB()), Bootstrap: true, Fast: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	require.Eventually(t, n.IsLeader, 5*time.Second, 20*time.Millisecond)
	return db, RaftReplicator{Node: n}
}

func settingValue(t *testing.T, db *storage.Database, key string) (string, bool) {
	t.Helper()
	var s models.Setting
	if err := db.DB().Where("key = ?", key).First(&s).Error; err != nil {
		return "", false
	}
	return s.Value, true
}

func TestSettingsAndAdminGoThroughReplication(t *testing.T) {
	db, repl := raftFixture(t, "127.0.0.1:18410")

	metrics := NewMetricsService(db)
	metrics.SetReplicator(repl)
	_, err := metrics.SetSources(MetricsSources{NetdataURL: "http://10.0.0.5:19999"})
	require.NoError(t, err)
	v, ok := settingValue(t, db, settingNetdataURL)
	require.True(t, ok)
	assert.Equal(t, "http://10.0.0.5:19999", v)
	_, err = metrics.SetSources(MetricsSources{})
	require.NoError(t, err)
	_, ok = settingValue(t, db, settingNetdataURL)
	assert.False(t, ok, "an empty address forgets the source")

	unifi, err := NewUnifiService(db)
	require.NoError(t, err)
	unifi.SetReplicator(repl)
	require.NoError(t, unifi.put(settingUnifiURL, "https://u"))
	_, ok = settingValue(t, db, settingUnifiURL)
	assert.True(t, ok)
	require.NoError(t, unifi.Forget())
	_, ok = settingValue(t, db, settingUnifiURL)
	assert.False(t, ok)

	auth := NewAuthService(db, nil, logger.Default())
	auth.SetReplicator(repl)
	_, err = auth.EnsureAdmin("pw-for-test")
	require.NoError(t, err)
	var u models.User
	require.NoError(t, db.DB().Where("username = ?", DefaultAdminUsername).First(&u).Error)
	assert.Equal(t, middleware.RoleAdmin, u.Role)
	assert.NotEmpty(t, u.PasswordHash)
}
