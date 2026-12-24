package services

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// haFixture is a three-server HA cluster whose first server is the endpoint the
// kubeconfig points at, plus the lifeFixture's worker.
func haFixture(t *testing.T) (*lifeFixture, *models.Node, *models.Node) {
	t.Helper()
	f := newLifeFixture(t)
	require.NoError(t, f.db.DB().Model(f.cluster).Updates(map[string]interface{}{"ha": true,
		"kube_config": base64.StdEncoding.EncodeToString([]byte("server: https://10.0.0.10:6443"))}).Error)
	require.NoError(t, f.db.DB().First(f.cluster, f.cluster.ID).Error)
	s2 := f.addNode(t, "server2", "10.0.0.12", models.NodeRoleMaster)
	s3 := f.addNode(t, "server3", "10.0.0.13", models.NodeRoleMaster)
	f.kube.ready = map[string]bool{"master": true, "server2": true, "server3": true, "worker": true}
	return f, s2, s3
}

func TestRemovingADeadServerDeletesItsNodeThenUnlinksIt(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.agent.setDown("server2", true)
	f.kube.ready["server2"] = false

	res, err := f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{})
	require.NoError(t, err)
	assert.Contains(t, res.Warnings[0], "Two servers are left")
	assert.True(t, f.kube.has("delete server2"))
	assert.True(t, f.kube.has("delete-pinode server2"))

	n := f.node(t, s2.ID)
	assert.Nil(t, n.ClusterID, "unlinked only after the node was gone from Kubernetes")
	assert.True(t, n.K3sCleanupPending, "a dead server has K3s cleaned up when its agent returns, before K3s can rejoin")
	assert.NotNil(t, f.node(t, f.master.ID).ClusterID, "the other servers stay linked")
}

func TestTheEndpointMovesWhenTheRemovedServerWasIt(t *testing.T) {
	f, _, _ := haFixture(t)
	f.agent.setDown("master", true)
	f.kube.ready["master"] = false

	_, err := f.k3s.RemoveServer(context.Background(), f.master.ID, RemoveServerOptions{})
	require.NoError(t, err)
	var c models.Cluster
	require.NoError(t, f.db.DB().First(&c, f.cluster.ID).Error)
	assert.NotEqual(t, "https://10.0.0.10:6443", c.MasterEndpoint)
	raw, _ := base64.StdEncoding.DecodeString(c.KubeConfig)
	assert.NotContains(t, string(raw), "10.0.0.10", "the kubeconfig no longer points at the dead server")
	assert.Contains(t, string(raw), c.MasterEndpoint)
}

func TestARunningServerIsNotRemovedUnlessForced(t *testing.T) {
	f, s2, _ := haFixture(t)
	_, err := f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{})
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "force")
	assert.False(t, f.kube.has("delete server2"))
	assert.NotNil(t, f.node(t, s2.ID).ClusterID)

	_, err = f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{Force: true})
	require.NoError(t, err)
	assert.True(t, f.kube.has("delete server2"))
	assert.Nil(t, f.node(t, s2.ID).ClusterID)
	assert.Equal(t, []string{"server2"}, f.agent.removed, "a live server taken out on purpose has K3s removed too")
}

func TestARemovalThatCannotKeepQuorumIsRefusedBeforeAnythingChanges(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.agent.setDown("server2", true)
	f.kube.ready["server2"] = false
	f.kube.ready["server3"] = false // a second server is down: 3 members need 2 up, only 1 would remain

	_, err := f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{})
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "lost quorum")
	assert.False(t, f.kube.has("delete server2"))
	assert.NotNil(t, f.node(t, s2.ID).ClusterID, "still linked, safe to try again")
}

func TestOnlyAnHAClusterWithEnoughServersLosesOne(t *testing.T) {
	f := newLifeFixture(t)
	_, err := f.k3s.RemoveServer(context.Background(), f.master.ID, RemoveServerOptions{Force: true})
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "single server")

	f2, s2, s3 := haFixture(t)
	require.NoError(t, f2.db.DB().Model(&models.Node{}).Where("id = ?", s3.ID).Update("cluster_id", nil).Error)
	_, err = f2.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{Force: true})
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "at least 2 servers left")
	assert.False(t, f2.kube.has("delete server2"))
}

func TestWorkersAndOtherClustersAreNotServers(t *testing.T) {
	f, _, _ := haFixture(t)
	_, err := f.k3s.RemoveServer(context.Background(), f.worker.ID, RemoveServerOptions{Force: true})
	assert.ErrorIs(t, err, ErrConflict)
}

func TestOnlyOneServerRemovalRunsPerCluster(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.agent.setDown("server2", true)
	f.kube.ready["server2"] = false
	key := f.k3s.clusterLeaseKey("remove-server", f.cluster.ID)
	require.True(t, f.k3s.running.begin(key))
	_, err := f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{})
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "already being removed")
	f.k3s.running.end(key)
	_, err = f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{})
	assert.NoError(t, err)
}
