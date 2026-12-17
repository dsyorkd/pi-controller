package services

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

type fakeInspector struct {
	info *k8s.ClusterInfo
	err  error
}

func (f *fakeInspector) GetClusterInfo(context.Context) (*k8s.ClusterInfo, error) {
	return f.info, f.err
}

func newMonitorFixture(t *testing.T, insp *fakeInspector) (*ClusterMonitor, *storage.Database, *models.Cluster, *recordingPub) {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	m := NewClusterMonitor(db, log, func([]byte) (KubeInspector, error) { return insp, nil })
	pub := &recordingPub{}
	m.SetPublisher(pub)

	c := &models.Cluster{Name: "lab", Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString([]byte("kc"))}
	require.NoError(t, db.DB().Create(c).Error)
	return m, db, c, pub
}

func addMonitored(t *testing.T, db *storage.Database, c *models.Cluster, name, mac string, status models.NodeStatus) {
	t.Helper()
	n := &models.Node{Name: name, IPAddress: "10.0.0." + name, MACAddress: mac, ClusterID: &c.ID, Status: status}
	require.NoError(t, db.DB().Create(n).Error)
}

func TestMonitor_AllReadyKeepsActiveAndSyncsNodes(t *testing.T) {
	insp := &fakeInspector{info: &k8s.ClusterInfo{TotalNodes: 2, ReadyNodes: 2, Nodes: []k8s.NodeInfo{
		{Name: "pi1", Ready: true, Version: "v1.31.4+k3s1"}, {Name: "PI2", Ready: true, Version: "v1.31.4+k3s1"},
	}}}
	m, db, c, _ := newMonitorFixture(t, insp)
	addMonitored(t, db, c, "pi1", "02:00:00:00:00:01", models.NodeStatusNotReady)
	addMonitored(t, db, c, "pi2", "02:00:00:00:00:02", models.NodeStatusReady)

	m.CheckAll(context.Background())

	var nodes []models.Node
	require.NoError(t, db.DB().Order("id").Find(&nodes).Error)
	assert.Equal(t, models.NodeStatusReady, nodes[0].Status)
	assert.Equal(t, "v1.31.4+k3s1", nodes[0].KubeVersion)
	assert.Equal(t, "pi1", nodes[0].NodeName)
	assert.Equal(t, "PI2", nodes[1].NodeName, "matched case-insensitively")
	var got models.Cluster
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusActive, got.Status)
}

func TestMonitor_NotReadyNodeDegradesThenRecovers(t *testing.T) {
	insp := &fakeInspector{info: &k8s.ClusterInfo{TotalNodes: 2, ReadyNodes: 1, Nodes: []k8s.NodeInfo{
		{Name: "pi1", Ready: true}, {Name: "pi2", Ready: false},
	}}}
	m, db, c, pub := newMonitorFixture(t, insp)
	addMonitored(t, db, c, "pi1", "02:00:00:00:00:01", models.NodeStatusReady)
	addMonitored(t, db, c, "pi2", "02:00:00:00:00:02", models.NodeStatusReady)

	m.CheckAll(context.Background())
	var got models.Cluster
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusDegraded, got.Status)
	assert.Equal(t, "pi2 not ready (1 of 2 nodes ready)", got.StatusMessage)
	var n2 models.Node
	require.NoError(t, db.DB().Where("name = ?", "pi2").First(&n2).Error)
	assert.Equal(t, models.NodeStatusNotReady, n2.Status)
	assert.Contains(t, pub.events, EventClusterUpdated)
	assert.Contains(t, pub.events, EventNodeUpdated)

	insp.info = &k8s.ClusterInfo{TotalNodes: 2, ReadyNodes: 2, Nodes: []k8s.NodeInfo{{Name: "pi1", Ready: true}, {Name: "pi2", Ready: true}}}
	m.CheckAll(context.Background())
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusActive, got.Status)
	assert.Empty(t, got.StatusMessage)
}

func TestMonitor_UnreachableAPIDegradesAndLeavesNodes(t *testing.T) {
	insp := &fakeInspector{err: errors.New("connection refused")}
	m, db, c, _ := newMonitorFixture(t, insp)
	addMonitored(t, db, c, "pi1", "02:00:00:00:00:01", models.NodeStatusReady)

	m.CheckAll(context.Background())

	var got models.Cluster
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusDegraded, got.Status)
	assert.Contains(t, got.StatusMessage, "connection refused")
	var n models.Node
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, models.NodeStatusReady, n.Status, "node status is unknown, so it is not guessed")
}

func TestMonitor_IgnoresOtherStatesAndProvisioningNodes(t *testing.T) {
	insp := &fakeInspector{info: &k8s.ClusterInfo{TotalNodes: 1, ReadyNodes: 1, Nodes: []k8s.NodeInfo{{Name: "pi1", Ready: true}}}}
	m, db, c, _ := newMonitorFixture(t, insp)
	addMonitored(t, db, c, "pi1", "02:00:00:00:00:01", models.NodeStatusProvisioning)

	m.CheckAll(context.Background())
	var n models.Node
	require.NoError(t, db.DB().First(&n).Error)
	assert.Equal(t, models.NodeStatusProvisioning, n.Status, "the install watcher owns provisioning nodes")

	require.NoError(t, db.DB().Model(c).Update("status", models.ClusterStatusFailed).Error)
	insp.err = errors.New("should not be called")
	m.CheckAll(context.Background())
	var got models.Cluster
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusFailed, got.Status)
}

func TestMonitor_Live(t *testing.T) {
	insp := &fakeInspector{info: &k8s.ClusterInfo{Version: "v1.31.4+k3s1", TotalNodes: 1, ReadyNodes: 1}}
	m, db, c, _ := newMonitorFixture(t, insp)

	info, err := m.Live(context.Background(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, "v1.31.4+k3s1", info.Version)

	_, err = m.Live(context.Background(), 999)
	assert.True(t, IsNotFound(err))

	empty := &models.Cluster{Name: "empty"}
	require.NoError(t, db.DB().Create(empty).Error)
	_, err = m.Live(context.Background(), empty.ID)
	assert.True(t, IsConflict(err))

	insp.err = errors.New("down")
	_, err = m.Live(context.Background(), c.ID)
	assert.True(t, IsAgentUnavailable(err))
}

func TestMonitor_HAFallsBackToAnotherServerWhenFirstIsDown(t *testing.T) {
	m, db, c, _ := newMonitorFixture(t, &fakeInspector{})
	require.NoError(t, db.DB().Model(c).Updates(map[string]interface{}{
		"ha": true, "master_endpoint": "https://10.0.0.4:6443",
		"kube_config": base64.StdEncoding.EncodeToString([]byte("server: https://10.0.0.4:6443\n")),
	}).Error)
	for _, n := range []struct{ name, ip string }{{"pi-04", "10.0.0.4"}, {"pi-05", "10.0.0.5"}} {
		require.NoError(t, db.DB().Create(&models.Node{Name: n.name, IPAddress: n.ip, MACAddress: "02:00:00:00:00:" + n.name[3:], ClusterID: &c.ID,
			Role: models.NodeRoleMaster, Status: models.NodeStatusReady}).Error)
	}
	up := &fakeInspector{info: &k8s.ClusterInfo{TotalNodes: 2, ReadyNodes: 1, Nodes: []k8s.NodeInfo{
		{Name: "pi-04", Ready: false}, {Name: "pi-05", Ready: true},
	}}}
	m.factory = func(kc []byte) (KubeInspector, error) {
		if strings.Contains(string(kc), "10.0.0.4") {
			return &fakeInspector{err: errors.New("connection refused")}, nil
		}
		return up, nil
	}

	m.CheckAll(context.Background())

	var got models.Cluster
	require.NoError(t, db.DB().First(&got, c.ID).Error)
	assert.Equal(t, models.ClusterStatusDegraded, got.Status)
	assert.Equal(t, "pi-04 not ready (1 of 2 nodes ready)", got.StatusMessage)
	assert.NotContains(t, got.StatusMessage, "unreachable")
}

func TestMonitor_ReadyNodeIsSeenEveryCheck(t *testing.T) {
	insp := &fakeInspector{info: &k8s.ClusterInfo{TotalNodes: 2, ReadyNodes: 1, Nodes: []k8s.NodeInfo{{Name: "pi1", Ready: true}, {Name: "pi2", Ready: false}}}}
	m, db, c, _ := newMonitorFixture(t, insp)
	addMonitored(t, db, c, "pi1", "02:00:00:00:00:01", models.NodeStatusReady)
	addMonitored(t, db, c, "pi2", "02:00:00:00:00:02", models.NodeStatusNotReady)
	old := time.Now().Add(-24 * time.Hour)
	require.NoError(t, db.DB().Model(&models.Node{}).Where("1 = 1").Update("last_seen", old).Error)

	m.CheckAll(context.Background())

	var nodes []models.Node
	require.NoError(t, db.DB().Order("id").Find(&nodes).Error)
	assert.WithinDuration(t, time.Now(), nodes[0].LastSeen, time.Minute, "ready and unchanged: still seen")
	assert.WithinDuration(t, old, nodes[1].LastSeen, time.Second, "a not-ready node was not seen")
}
