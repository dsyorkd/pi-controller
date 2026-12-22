package controller

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func testDB(t *testing.T) *storage.Database {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func replConfig(t *testing.T, id string, port int, bootstrap bool) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	cfg.App.DataDir = t.TempDir()
	cfg.Fleet.AdvertiseAddr = "127.0.0.1"
	cfg.Fleet.Replication = config.ReplicationConfig{Enabled: true, Port: port, Bootstrap: bootstrap, NodeID: id}
	return cfg
}

func TestReplicationIsOffUnlessEnabled(t *testing.T) {
	node, err := startReplication(&config.Config{}, testDB(t), logger.Default())
	require.NoError(t, err)
	assert.Nil(t, node)
}

func TestReplicationNeedsAnAddressOthersCanReach(t *testing.T) {
	cfg := replConfig(t, "a", 18500, true)
	cfg.Fleet.AdvertiseAddr = ""
	_, err := startReplication(cfg, testDB(t), logger.Default())
	assert.ErrorContains(t, err, "advertise_addr")
}

func TestTheFirstNodeSharesWhatItHoldsAndAJoinerReceivesIt(t *testing.T) {
	log := logger.Default()
	seedDB := testDB(t)
	require.NoError(t, seedDB.DB().Create(&models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "aa:00:00:00:00:03"}).Error)
	require.NoError(t, seedDB.DB().Create(&models.User{Username: "admin", PasswordHash: "hash", Role: "admin"}).Error)

	seed, err := startReplication(replConfig(t, "pi-03", 18501, true), seedDB, log)
	require.NoError(t, err)
	require.NotNil(t, seed)
	t.Cleanup(func() { _ = seed.Close() })

	joinDB := testDB(t)
	joiner, err := startReplication(replConfig(t, "pi-04", 18502, false), joinDB, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = joiner.Close() })
	require.NoError(t, seed.AddVoter("pi-04", "127.0.0.1:18502"))

	require.Eventually(t, func() bool {
		var nodes, users int64
		joinDB.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:03").Count(&nodes)
		joinDB.DB().Model(&models.User{}).Where("username = ?", "admin").Count(&users)
		return nodes == 1 && users == 1
	}, 10*time.Second, 50*time.Millisecond, "the joiner receives the seed's records")
}

func TestANodeWithRecordsOfItsOwnRefusesToJoin(t *testing.T) {
	db := testDB(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-09", IPAddress: "10.0.0.9", MACAddress: "aa:00:00:00:00:09"}).Error)
	_, err := startReplication(replConfig(t, "pi-09", 18503, false), db, logger.Default())
	assert.ErrorContains(t, err, "already has")
}
