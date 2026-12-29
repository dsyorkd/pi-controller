package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func testDB(t *testing.T) *storage.Database {
	t.Helper()
	db, err := storage.New(&storage.Config{Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestSeedClusterPutsTheNodeInAsItsServer(t *testing.T) {
	db := testDB(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "browser-node", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:01"}).Error)

	require.NoError(t, seedCluster(db, "browser-cluster", "https://127.0.0.1:6443", "browser-node", []byte("kubeconfig")))

	var c models.Cluster
	require.NoError(t, db.DB().Where("name = ?", "browser-cluster").Take(&c).Error)
	assert.Equal(t, "https://127.0.0.1:6443", c.MasterEndpoint)
	assert.Equal(t, "a3ViZWNvbmZpZw==", c.KubeConfig)
	var n models.Node
	require.NoError(t, db.DB().Where("name = ?", "browser-node").Take(&n).Error)
	require.NotNil(t, n.ClusterID)
	assert.Equal(t, c.ID, *n.ClusterID)
	assert.Equal(t, models.NodeRoleMaster, n.Role)
}

func TestSeedClusterRefusesAnUnknownNode(t *testing.T) {
	err := seedCluster(testDB(t), "browser-cluster", "https://127.0.0.1:6443", "ghost", []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}
