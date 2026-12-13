package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Regression: Deprovision used to Save() a node that still carried its loaded
// Cluster association, which re-linked it and reported success without
// actually removing the node from the cluster.
func TestNodeService_DeprovisionClearsCluster(t *testing.T) {
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	cluster := &models.Cluster{Name: "c1", Status: models.ClusterStatusActive}
	require.NoError(t, db.DB().Create(cluster).Error)
	node := &models.Node{
		Name: "n1", IPAddress: "10.0.0.5", MACAddress: "02:00:00:00:00:01",
		Status: models.NodeStatusReady, ClusterID: &cluster.ID, NodeName: "n1-k8s", KubeVersion: "v1.30",
	}
	require.NoError(t, db.DB().Create(node).Error)

	svc := NewNodeService(db, log)
	require.NoError(t, svc.Deprovision(node.ID))

	got, err := svc.GetByID(node.ID, false)
	require.NoError(t, err)
	assert.Nil(t, got.ClusterID)
	assert.Nil(t, got.Cluster)
	assert.Equal(t, models.NodeStatusDiscovered, got.Status)
	assert.Empty(t, got.NodeName)
	assert.Empty(t, got.KubeVersion)
}
