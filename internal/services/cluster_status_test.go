package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestClusterUpdate_ClientCannotSetLifecycleStatus(t *testing.T) {
	f := newK3sFixture(t)
	svc := NewClusterService(f.db, f.k3s.logger)
	set := func(st models.ClusterStatus) error {
		_, err := svc.Update(f.cluster.ID, UpdateClusterRequest{Status: &st})
		return err
	}
	for _, st := range []models.ClusterStatus{models.ClusterStatusActive, models.ClusterStatusFailed, models.ClusterStatusProvisioning} {
		assert.True(t, IsInvalidInput(set(st)), "pending -> %s", st)
	}
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("status", models.ClusterStatusActive).Error)
	require.NoError(t, set(models.ClusterStatusMaintenance))
	assert.True(t, IsInvalidInput(set(models.ClusterStatusFailed)))
	require.NoError(t, set(models.ClusterStatusActive))
}
