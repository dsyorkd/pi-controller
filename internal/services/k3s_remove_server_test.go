package services

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// haFixture is a three-server HA cluster whose first server is the endpoint the
// kubeconfig points at, plus the lifeFixture's worker. Kubernetes lists all three
// servers as ready.
func haFixture(t *testing.T) (*lifeFixture, *models.Node, *models.Node) {
	t.Helper()
	f := newLifeFixture(t)
	require.NoError(t, f.db.DB().Model(f.cluster).Updates(map[string]interface{}{"ha": true,
		"kube_config": base64.StdEncoding.EncodeToString([]byte("server: https://10.0.0.10:6443"))}).Error)
	require.NoError(t, f.db.DB().First(f.cluster, f.cluster.ID).Error)
	s2 := f.addNode(t, "server2", "10.0.0.12", models.NodeRoleMaster)
	s3 := f.addNode(t, "server3", "10.0.0.13", models.NodeRoleMaster)
	f.kube.ready = map[string]bool{"master": true, "server2": true, "server3": true, "worker": true}
	since := time.Now().Add(-48 * time.Hour)
	f.kube.servers = []k8s.ServerNode{
		{Name: "master", InternalIP: "10.0.0.10", Ready: true, ReadySince: since},
		{Name: "server2", InternalIP: "10.0.0.12", Ready: true, ReadySince: since},
		{Name: "server3", InternalIP: "10.0.0.13", Ready: true, ReadySince: since},
	}
	return f, s2, s3
}

// kill makes Kubernetes see the server as not ready since the given time, and its agent silent.
func (f *lifeFixture) kill(name string, since time.Time) {
	f.agent.setDown(name, true)
	f.kube.mu.Lock()
	defer f.kube.mu.Unlock()
	for i := range f.kube.servers {
		if f.kube.servers[i].Name == name {
			f.kube.servers[i].Ready = false
			f.kube.servers[i].ReadySince = since
		}
	}
}

func remove(f *lifeFixture, n *models.Node, force bool) (RemoveServerResult, error) {
	return f.k3s.RemoveServer(context.Background(), n.ID, RemoveServerOptions{Actor: "ada", Confirm: n.Name, Force: force})
}

func TestRemovingADeadServerDeletesItsNodeThenUnlinksIt(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))

	res, err := remove(f, s2, false)
	require.NoError(t, err)
	joined := ""
	for _, w := range res.Warnings {
		joined += w + "\n"
	}
	assert.Contains(t, joined, "Two servers are left")
	assert.Contains(t, joined, "wipe or reinstall")
	assert.Contains(t, joined, "not yet on real nodes")
	assert.True(t, f.kube.has("delete server2"))
	assert.True(t, f.kube.has("delete-pinode server2"))

	n := f.node(t, s2.ID)
	assert.Nil(t, n.ClusterID, "unlinked only after the node was gone from Kubernetes")
	assert.True(t, n.K3sCleanupPending, "a dead server has K3s cleaned up when its agent returns, before K3s can rejoin")
	assert.NotNil(t, f.node(t, f.master.ID).ClusterID, "the other servers stay linked")

	var rec models.NodeAction
	require.NoError(t, f.db.DB().Where("area = ?", "cluster").First(&rec).Error)
	assert.Equal(t, "ada", rec.Actor)
	assert.Equal(t, "remove-server", rec.Action)
	assert.Equal(t, models.NodeActionOK, rec.Result)
	_, marker := settingValueFor(t, f, removalMarkerKey(s2))
	assert.False(t, marker, "the marker is cleared once the node is unlinked")
}

func settingValueFor(t *testing.T, f *lifeFixture, key string) (string, bool) {
	t.Helper()
	var row models.Setting
	if f.db.DB().Where("key = ?", key).First(&row).Error != nil {
		return "", false
	}
	return row.Value, true
}

func TestTheEndpointMovesWhenTheRemovedServerWasIt(t *testing.T) {
	f, _, _ := haFixture(t)
	f.kill("master", time.Now().Add(-time.Hour))

	_, err := remove(f, f.master, false)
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
	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "force")
	assert.False(t, f.kube.has("delete server2"))
	assert.NotNil(t, f.node(t, s2.ID).ClusterID)

	res, err := remove(f, s2, true)
	require.NoError(t, err)
	assert.Contains(t, res.Warnings[len(res.Warnings)-1], "re-created its Kubernetes Node")
	assert.True(t, f.kube.has("delete server2"))
	assert.Nil(t, f.node(t, s2.ID).ClusterID)
	assert.Equal(t, []string{"server2"}, f.agent.removed, "a live server taken out on purpose has K3s removed too")
	var rec models.NodeAction
	require.NoError(t, f.db.DB().Where("area = ? AND action LIKE ?", "cluster", "%force%").First(&rec).Error)
}

// One reading is not enough: a server that has only just gone not ready is not dead yet.
func TestAServerIsDeadOnlyAfterBeingNotReadyForAWhile(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-2*time.Minute))

	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "counts as dead after 10m0s")
	assert.False(t, f.kube.has("delete server2"))
	assert.NotNil(t, f.node(t, s2.ID).ClusterID)

	f.k3s.now = func() time.Time { return time.Now().Add(15 * time.Minute) }
	_, err = remove(f, s2, false)
	assert.NoError(t, err, "later it is")
}

func TestADeadServerWithAnAnsweringAgentIsNotDead(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	f.agent.setDown("server2", false) // Kubernetes cannot see it, but its agent answers
	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.False(t, f.kube.has("delete server2"))
}

func TestARemovalThatCannotKeepQuorumIsRefusedBeforeAnythingChanges(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	f.kill("server3", time.Now().Add(-time.Hour)) // 3 members need 2 up; only 1 would remain

	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "lost quorum")
	assert.False(t, f.kube.has("delete server2"))
	assert.NotNil(t, f.node(t, s2.ID).ClusterID, "still linked, safe to try again")
}

// The server is matched to its Kubernetes node by address as well as name, and
// a node that is not there is "cannot tell", not "dead".
func TestAServerKubernetesCannotIdentifyIsNotRemoved(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	f.kube.mu.Lock()
	f.kube.servers[1].InternalIP = "10.9.9.9" // same name, a different machine
	f.kube.mu.Unlock()
	_, err := remove(f, s2, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "10.9.9.9")
	assert.False(t, f.kube.has("delete server2"))

	f2, s2b, _ := haFixture(t)
	f2.kube.mu.Lock()
	f2.kube.servers = append(f2.kube.servers[:1], f2.kube.servers[2:]...) // server2 not listed at all
	f2.kube.mu.Unlock()
	_, err = remove(f2, s2b, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.NotNil(t, f2.node(t, s2b.ID).ClusterID, "a missing Node must not be treated as a dead one")
	assert.False(t, f2.kube.has("delete server2"))
}

// A retry after the Node was already deleted finishes the job, but only because a
// marker says the removal was decided.
func TestARetryAfterTheNodeWasDeletedIsAcceptedOnlyWithTheMarker(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	f.kube.mu.Lock()
	f.kube.servers = append(f.kube.servers[:1], f.kube.servers[2:]...) // the Node is gone already
	f.kube.mu.Unlock()

	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict, "no marker: not found is not proof")
	assert.NotNil(t, f.node(t, s2.ID).ClusterID)

	require.NoError(t, putSetting(f.db.DB(), nil, removalMarkerKey(s2), time.Now().UTC().Format(time.RFC3339)))
	_, err = remove(f, s2, false)
	require.NoError(t, err)
	assert.Nil(t, f.node(t, s2.ID).ClusterID)
}

// The cluster's own list of control plane nodes must match pi's records.
func TestAServerPiDoesNotKnowAboutStopsTheRemoval(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	f.kube.mu.Lock()
	f.kube.servers = append(f.kube.servers, k8s.ServerNode{Name: "handmade", InternalIP: "10.0.0.99", Ready: true, ReadySince: time.Now().Add(-time.Hour)})
	f.kube.mu.Unlock()
	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "Kubernetes lists 4 control plane servers")
	assert.False(t, f.kube.has("delete server2"))
}

func TestRemovalNeedsTheServersNameAsConfirmation(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	_, err := f.k3s.RemoveServer(context.Background(), s2.ID, RemoveServerOptions{Actor: "ada", Force: true})
	assert.True(t, IsInvalidInput(err))
	assert.Contains(t, err.Error(), "confirm=server2")
	assert.False(t, f.kube.has("delete server2"))
}

func TestARefusedRemovalIsOnRecordAsFailed(t *testing.T) {
	f, s2, _ := haFixture(t) // running, so refused
	_, err := remove(f, s2, false)
	require.Error(t, err)
	var rec models.NodeAction
	require.NoError(t, f.db.DB().Where("area = ?", "cluster").First(&rec).Error)
	assert.Equal(t, models.NodeActionFailed, rec.Result)
	assert.Contains(t, rec.Detail, "still looks alive")
}

func TestOnlyAnHAClusterWithEnoughServersLosesOne(t *testing.T) {
	f := newLifeFixture(t)
	_, err := remove(f, f.master, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "single server")

	f2, s2, s3 := haFixture(t)
	require.NoError(t, f2.db.DB().Model(&models.Node{}).Where("id = ?", s3.ID).Update("cluster_id", nil).Error)
	_, err = remove(f2, s2, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "at least 2 servers left")
	assert.False(t, f2.kube.has("delete server2"))
}

func TestWorkersAreNotServers(t *testing.T) {
	f, _, _ := haFixture(t)
	_, err := remove(f, f.worker, true)
	assert.ErrorIs(t, err, ErrConflict)
}

func TestOnlyOneServerRemovalRunsPerCluster(t *testing.T) {
	f, s2, _ := haFixture(t)
	f.kill("server2", time.Now().Add(-time.Hour))
	key := f.k3s.clusterLeaseKey("remove-server", f.cluster.ID)
	require.True(t, f.k3s.running.begin(key))
	_, err := remove(f, s2, false)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "already being removed")
	f.k3s.running.end(key)
	_, err = remove(f, s2, false)
	assert.NoError(t, err)
}
