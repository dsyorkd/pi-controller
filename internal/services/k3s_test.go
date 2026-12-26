package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeK3sAgent struct {
	mu         sync.Mutex
	installErr error
	status     *pb.GetK3SStatusResponse
	installs   []*pb.InstallK3SRequest
	uninstalls int
	// versions says which K3s a server node runs; those nodes answer as installed
	// servers whatever the shared status is.
	versions map[uint]string
	errs     map[uint]error // nodes whose agent errors instead of answering
}

func (f *fakeK3sAgent) InstallK3s(_ context.Context, _ *models.Node, req *pb.InstallK3SRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installs = append(f.installs, req)
	return f.installErr
}

func (f *fakeK3sAgent) UninstallK3s(context.Context, *models.Node) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uninstalls++
	return nil
}

func (f *fakeK3sAgent) K3sStatus(_ context.Context, node *models.Node, _ bool) (*pb.GetK3SStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.errs[node.ID]; ok {
		return nil, err
	}
	if v, ok := f.versions[node.ID]; ok {
		return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLED, Version: v}, nil
	}
	return f.status, nil
}

type recordingPub struct {
	mu     sync.Mutex
	events []string
}

func (r *recordingPub) Publish(_, event string, _ interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

type k3sFixture struct {
	db      *storage.Database
	agent   *fakeK3sAgent
	k3s     *K3sService
	nodes   *NodeService
	pub     *recordingPub
	cluster *models.Cluster
}

func newK3sFixture(t *testing.T) *k3sFixture {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	agent := &fakeK3sAgent{status: &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}}
	k3s := NewK3sService(db, log, agent)
	k3s.pollInterval = time.Millisecond
	k3s.timeout = 2 * time.Second
	pub := &recordingPub{}
	k3s.SetPublisher(pub)
	t.Cleanup(k3s.Close)

	nodes := NewNodeService(db, log)
	nodes.SetK3s(k3s)

	cluster := &models.Cluster{Name: "home", Status: models.ClusterStatusPending}
	require.NoError(t, db.DB().Create(cluster).Error)
	return &k3sFixture{db: db, agent: agent, k3s: k3s, nodes: nodes, pub: pub, cluster: cluster}
}

func (f *k3sFixture) addNode(t *testing.T, name, ip, mac string) *models.Node {
	t.Helper()
	n := &models.Node{Name: name, IPAddress: ip, MACAddress: mac, AgentToken: "tok-" + name, Status: models.NodeStatusDiscovered, Role: models.NodeRoleWorker}
	require.NoError(t, f.db.DB().Create(n).Error)
	return n
}

func (f *k3sFixture) installed(server bool) {
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLED, Version: "v1.31.4+k3s1"}
	if server {
		f.agent.status.NodeToken = "K10secret::server:abc"
		f.agent.status.Kubeconfig = "server: https://127.0.0.1:6443\n"
	}
}

func (f *k3sFixture) reload(t *testing.T) (models.Cluster, []models.Node) {
	t.Helper()
	var c models.Cluster
	require.NoError(t, f.db.DB().First(&c, f.cluster.ID).Error)
	var ns []models.Node
	require.NoError(t, f.db.DB().Order("id").Find(&ns).Error)
	return c, ns
}

func bootstrapped(t *testing.T, f *k3sFixture) *models.Node {
	t.Helper()
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)
	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)
	f.k3s.Wait()
	f.runs(master, "v1.31.4+k3s1")
	return master
}

// runs makes the node answer as a running K3s server of that version.
func (f *k3sFixture) runs(n *models.Node, version string) {
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	if f.agent.versions == nil {
		f.agent.versions = map[uint]string{}
	}
	f.agent.versions[n.ID] = version
}

func TestK3s_BootstrapSuccess(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)

	got, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "v1.31.4+k3s1", false)
	require.NoError(t, err)
	assert.Equal(t, models.ClusterStatusProvisioning, got.Status)
	f.k3s.Wait()

	require.Len(t, f.agent.installs, 1)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, f.agent.installs[0].Role)
	assert.Equal(t, "v1.31.4+k3s1", f.agent.installs[0].Version)

	c, ns := f.reload(t)
	assert.Equal(t, models.ClusterStatusActive, c.Status)
	assert.Equal(t, "https://10.0.0.10:6443", c.MasterEndpoint)
	assert.Equal(t, "K10secret::server:abc", c.NodeToken)
	assert.Equal(t, "v1.31.4+k3s1", c.Version)
	assert.Empty(t, c.StatusMessage)
	kc, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	require.NoError(t, err)
	assert.Equal(t, "server: https://10.0.0.10:6443\n", string(kc), "kubeconfig must point at the node, not loopback")

	require.Len(t, ns, 1)
	assert.Equal(t, models.NodeStatusReady, ns[0].Status)
	assert.Equal(t, models.NodeRoleMaster, ns[0].Role)
	assert.Equal(t, &c.ID, ns[0].ClusterID)
	assert.Equal(t, "v1.31.4+k3s1", ns[0].KubeVersion)
	assert.Contains(t, f.pub.events, EventClusterUpdated)
}

func TestK3s_BootstrapFailureIsRecorded(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_FAILED, Message: "installer exited 1"}

	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)
	f.k3s.Wait()

	c, ns := f.reload(t)
	assert.Equal(t, models.ClusterStatusFailed, c.Status)
	assert.Equal(t, "installer exited 1", c.StatusMessage)
	assert.Equal(t, models.NodeStatusFailed, ns[0].Status)
}

func TestK3s_BootstrapTimesOut(t *testing.T) {
	f := newK3sFixture(t)
	f.k3s.timeout = 30 * time.Millisecond
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")

	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)
	f.k3s.Wait()

	c, _ := f.reload(t)
	assert.Equal(t, models.ClusterStatusFailed, c.Status)
	assert.Contains(t, c.StatusMessage, "timed out")
}

func TestK3s_BootstrapAgentUnreachable(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f.agent.installErr = errors.New("connection refused")

	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.Error(t, err)
	assert.True(t, IsAgentUnavailable(err))

	c, ns := f.reload(t)
	assert.Equal(t, models.ClusterStatusFailed, c.Status)
	assert.Contains(t, c.StatusMessage, "connection refused")
	assert.Equal(t, models.NodeStatusFailed, ns[0].Status)
}

func TestK3s_BootstrapValidation(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")

	_, err := f.k3s.Bootstrap(999, master.ID, "", false)
	assert.True(t, IsNotFound(err))
	_, err = f.k3s.Bootstrap(f.cluster.ID, 999, "", false)
	assert.True(t, IsNotFound(err))

	noToken := &models.Node{Name: "raw", IPAddress: "10.0.0.11", MACAddress: "02:00:00:00:00:11"}
	require.NoError(t, f.db.DB().Create(noToken).Error)
	_, err = f.k3s.Bootstrap(f.cluster.ID, noToken.ID, "", false)
	assert.True(t, IsInvalidInput(err))

	other := &models.Cluster{Name: "other"}
	require.NoError(t, f.db.DB().Create(other).Error)
	taken := f.addNode(t, "taken", "10.0.0.12", "02:00:00:00:00:12")
	require.NoError(t, f.db.DB().Model(taken).Update("cluster_id", other.ID).Error)
	_, err = f.k3s.Bootstrap(f.cluster.ID, taken.ID, "", false)
	assert.True(t, IsConflict(err))

	assert.Empty(t, f.agent.installs, "nothing is installed when validation fails")

	f.installed(true)
	_, err = f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)
	f.k3s.Wait()
	_, err = f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	assert.True(t, IsConflict(err), "an active cluster cannot be bootstrapped again")
}

func TestK3s_ProvisionJoinsWorker(t *testing.T) {
	f := newK3sFixture(t)
	bootstrapped(t, f)
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()

	require.NoError(t, f.nodes.Provision(worker.ID, f.cluster.ID))
	got, err := f.nodes.GetByID(worker.ID, false)
	require.NoError(t, err)
	assert.Equal(t, models.NodeStatusProvisioning, got.Status)

	f.installed(false)
	f.k3s.Wait()

	req := f.agent.installs[len(f.agent.installs)-1]
	assert.Equal(t, pb.K3SRole_K3S_ROLE_AGENT, req.Role)
	assert.Equal(t, "https://10.0.0.10:6443", req.ServerUrl)
	assert.Equal(t, "K10secret::server:abc", req.Token)

	got, err = f.nodes.GetByID(worker.ID, false)
	require.NoError(t, err)
	assert.Equal(t, models.NodeStatusReady, got.Status)
	assert.Equal(t, f.cluster.ID, *got.ClusterID)
	assert.Equal(t, "v1.31.4+k3s1", got.KubeVersion)
}

func TestK3s_ProvisionRefusedUntilClusterActive(t *testing.T) {
	f := newK3sFixture(t)
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")

	err := f.nodes.Provision(worker.ID, f.cluster.ID)
	assert.True(t, IsConflict(err))
	got, _ := f.nodes.GetByID(worker.ID, false)
	assert.Nil(t, got.ClusterID)
	assert.Equal(t, models.NodeStatusDiscovered, got.Status)
}

func TestK3s_ProvisionRevertsWhenAgentUnreachable(t *testing.T) {
	f := newK3sFixture(t)
	bootstrapped(t, f)
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	f.agent.installErr = errors.New("no route to host")

	err := f.nodes.Provision(worker.ID, f.cluster.ID)
	require.Error(t, err)
	assert.True(t, IsAgentUnavailable(err))

	got, _ := f.nodes.GetByID(worker.ID, false)
	assert.Nil(t, got.ClusterID, "the node is not left half-assigned")
	assert.Equal(t, models.NodeStatusDiscovered, got.Status)
}

func TestK3s_DeprovisionUninstallsWorkerButNotActiveServer(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	require.NoError(t, f.db.DB().Model(worker).Updates(map[string]interface{}{"cluster_id": f.cluster.ID, "status": models.NodeStatusReady}).Error)

	require.NoError(t, f.nodes.Deprovision(worker.ID))
	f.k3s.Wait()
	assert.Equal(t, 1, f.agent.uninstalls)
	got, _ := f.nodes.GetByID(worker.ID, false)
	assert.Nil(t, got.ClusterID)

	err := f.nodes.Deprovision(master.ID)
	assert.True(t, IsConflict(err))
	f.k3s.Wait()
	assert.Equal(t, 1, f.agent.uninstalls, "the active server is left alone")
}

func TestK3s_ResumeFinishesInterruptedBootstrap(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	require.NoError(t, f.db.DB().Model(master).Updates(map[string]interface{}{"cluster_id": f.cluster.ID, "role": models.NodeRoleMaster, "status": models.NodeStatusProvisioning}).Error)
	require.NoError(t, f.db.DB().Model(f.cluster).Update("status", models.ClusterStatusProvisioning).Error)
	f.installed(true)

	f.k3s.Resume()
	f.k3s.Wait()

	c, _ := f.reload(t)
	assert.Equal(t, models.ClusterStatusActive, c.Status)
}

func TestNodeService_WithoutK3sOnlyTouchesDatabase(t *testing.T) {
	f := newK3sFixture(t)
	plain := NewNodeService(f.db, logger.Default())
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")

	require.NoError(t, plain.Provision(worker.ID, f.cluster.ID))
	got, _ := plain.GetByID(worker.ID, false)
	assert.Equal(t, models.NodeStatusProvisioning, got.Status)
	assert.Equal(t, f.cluster.ID, *got.ClusterID)
	assert.Empty(t, f.agent.installs)
}

func TestK3s_HABootstrapAndServerJoin(t *testing.T) {
	f := newK3sFixture(t)
	first := f.addNode(t, "server1", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)

	_, err := f.k3s.Bootstrap(f.cluster.ID, first.ID, "", true)
	require.NoError(t, err)
	f.k3s.Wait()
	require.Len(t, f.agent.installs, 1)
	assert.True(t, f.agent.installs[0].ClusterInit, "the first server starts etcd")
	f.runs(first, "v1.31.4+k3s1")
	c, _ := f.reload(t)
	assert.True(t, c.HA)
	assert.Equal(t, models.ClusterStatusActive, c.Status)

	second := f.addNode(t, "server2", "10.0.0.11", "02:00:00:00:00:11")
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()
	require.NoError(t, f.nodes.ProvisionAs(second.ID, f.cluster.ID, models.NodeRoleMaster))
	f.installed(false)
	f.k3s.Wait()

	req := f.agent.installs[len(f.agent.installs)-1]
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, req.Role)
	assert.False(t, req.ClusterInit)
	assert.Equal(t, "https://10.0.0.10:6443", req.ServerUrl)
	assert.Equal(t, "K10secret::server:abc", req.Token)
	got, err := f.nodes.GetByID(second.ID, false)
	require.NoError(t, err)
	assert.Equal(t, models.NodeRoleMaster, got.Role)
	assert.Equal(t, models.NodeStatusReady, got.Status)

	// Removing a control plane server is refused rather than leaving a dead etcd member
	assert.True(t, IsConflict(f.nodes.Deprovision(second.ID)))
}

func TestK3s_ExtraServerRefusedOnSingleServerCluster(t *testing.T) {
	f := newK3sFixture(t)
	bootstrapped(t, f)
	extra := f.addNode(t, "extra", "10.0.0.30", "02:00:00:00:00:30")

	err := f.nodes.ProvisionAs(extra.ID, f.cluster.ID, models.NodeRoleMaster)
	require.Error(t, err)
	assert.True(t, IsConflict(err))
	got, _ := f.nodes.GetByID(extra.ID, false)
	assert.Nil(t, got.ClusterID, "the node is left as it was")

	assert.True(t, IsInvalidInput(f.nodes.ProvisionAs(extra.ID, f.cluster.ID, "boss")))
}

func TestK3s_CreatedClusterStartsAndJoinsPlannedNodes(t *testing.T) {
	f := newK3sFixture(t)
	clusters := NewClusterService(f.db, logger.Default())
	m1 := f.addNode(t, "server1", "192.168.1.10", "02:00:00:00:00:21")
	m2 := f.addNode(t, "server2", "192.168.1.11", "02:00:00:00:00:22")
	w1 := f.addNode(t, "worker1", "192.168.1.12", "02:00:00:00:00:23")

	c, err := clusters.Create(CreateClusterRequest{
		Name:    "lab",
		Network: &models.ClusterNetwork{PodCIDR: "10.50.0.0/16", ServiceCIDR: "10.51.0.0/16", TLSSANs: []string{"k8s.lan"}},
		Nodes: []ClusterNodeRequest{
			{NodeID: m1.ID, Role: "master"}, {NodeID: m2.ID, Role: "master"}, {NodeID: w1.ID},
		},
	})
	require.NoError(t, err)
	assert.True(t, c.HA, "two control plane nodes imply a multi-server cluster")
	assert.Len(t, c.PlannedNodes, 3)
	var untouched models.Node
	require.NoError(t, f.db.DB().First(&untouched, w1.ID).Error)
	assert.Nil(t, untouched.ClusterID, "nothing is assigned until the cluster starts")

	f.installed(true)
	_, err = f.k3s.Bootstrap(c.ID, 0, "", false)
	require.NoError(t, err)
	f.k3s.Wait()

	require.Len(t, f.agent.installs, 3)
	first := f.agent.installs[0]
	assert.True(t, first.ClusterInit)
	assert.Equal(t, "10.50.0.0/16", first.ClusterCidr)
	assert.Equal(t, "10.51.0.0/16", first.ServiceCidr)
	assert.Equal(t, []string{"k8s.lan"}, first.TlsSan)
	for _, r := range f.agent.installs[1:] {
		assert.Equal(t, "https://192.168.1.10:6443", r.ServerUrl)
		if r.Role == pb.K3SRole_K3S_ROLE_SERVER {
			assert.Equal(t, "10.50.0.0/16", r.ClusterCidr, "extra servers use the same networking")
		} else {
			assert.Empty(t, r.ClusterCidr)
		}
	}
	var reloaded models.Cluster
	require.NoError(t, f.db.DB().First(&reloaded, c.ID).Error)
	assert.Empty(t, reloaded.PlannedNodes)
	assert.Equal(t, "10.50.0.0/16", reloaded.Network.PodCIDR)
	var w models.Node
	require.NoError(t, f.db.DB().First(&w, w1.ID).Error)
	assert.Equal(t, models.NodeRoleWorker, w.Role)
	assert.Equal(t, &c.ID, w.ClusterID)
}

func TestClusterService_CreateValidatesNetworkAndNodes(t *testing.T) {
	f := newK3sFixture(t)
	clusters := NewClusterService(f.db, logger.Default())
	n := f.addNode(t, "n1", "10.42.1.5", "02:00:00:00:00:31")
	other := f.addNode(t, "n2", "192.168.1.5", "02:00:00:00:00:32")

	_, err := clusters.Create(CreateClusterRequest{Name: "a", Network: &models.ClusterNetwork{PodCIDR: "nope"}})
	assert.True(t, IsInvalidInput(err))
	_, err = clusters.Create(CreateClusterRequest{Name: "b", Nodes: []ClusterNodeRequest{{NodeID: n.ID, Role: "master"}}})
	assert.True(t, IsInvalidInput(err), "a node inside the default pod network must be refused")
	_, err = clusters.Create(CreateClusterRequest{Name: "c", Nodes: []ClusterNodeRequest{{NodeID: other.ID}}})
	assert.True(t, IsInvalidInput(err), "nodes need a control plane node")
	_, err = clusters.Create(CreateClusterRequest{Name: "d", Start: true})
	assert.True(t, IsInvalidInput(err), "start needs a control plane node")
	_, err = clusters.Create(CreateClusterRequest{Name: "e", Nodes: []ClusterNodeRequest{{NodeID: 999, Role: "master"}}})
	assert.True(t, IsNotFound(err))
	_, err = clusters.Create(CreateClusterRequest{Name: "f", Nodes: []ClusterNodeRequest{{NodeID: other.ID, Role: "master"}, {NodeID: other.ID}}})
	assert.True(t, IsInvalidInput(err), "duplicate node")

	// Everything optional: a bare name still works.
	c, err := clusters.Create(CreateClusterRequest{Name: "bare"})
	require.NoError(t, err)
	assert.True(t, c.Network.IsZero())
}

// A degraded cluster is still a running cluster: the guards that protect an
// active one must hold, and a replacement worker must still be able to join.
func TestK3s_DegradedClusterKeepsItsGuards(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).
		Update("status", models.ClusterStatusDegraded).Error)
	installs, uninstalls := len(f.agent.installs), f.agent.uninstalls

	err := f.nodes.Deprovision(master.ID)
	assert.True(t, IsConflict(err), "the only server cannot be removed while the cluster is degraded")

	other := f.addNode(t, "other", "10.0.0.11", "02:00:00:00:00:11")
	_, err = f.k3s.Bootstrap(f.cluster.ID, other.ID, "", false)
	assert.True(t, IsConflict(err), "a degraded cluster is not bootstrapped again")

	f.k3s.Wait()
	assert.Equal(t, installs, len(f.agent.installs))
	assert.Equal(t, uninstalls, f.agent.uninstalls)
	c, _ := f.reload(t)
	assert.Equal(t, models.ClusterStatusDegraded, c.Status)

	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	f.installed(false)
	require.NoError(t, f.nodes.Provision(worker.ID, f.cluster.ID), "a replacement worker can join a degraded cluster")
	f.k3s.Wait()
}

func TestK3s_ServerCannotBeRemovedWhileClusterInstalls(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	require.NoError(t, f.db.DB().Model(master).Updates(map[string]interface{}{
		"cluster_id": f.cluster.ID, "role": models.NodeRoleMaster}).Error)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).
		Update("status", models.ClusterStatusProvisioning).Error)

	err := f.nodes.Deprovision(master.ID)
	assert.True(t, IsConflict(err))
	assert.Zero(t, f.agent.uninstalls)
}

// A controller restart in the middle of an install is not a failure: nothing
// is recorded, and the next start collects the install's credentials.
func TestK3s_RestartMidBootstrapIsNotAFailure(t *testing.T) {
	f := newK3sFixture(t) // the agent reports "installing"
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)

	f.k3s.Close() // the controller stops while K3s is still installing
	c, ns := f.reload(t)
	assert.Equal(t, models.ClusterStatusProvisioning, c.Status)
	assert.Equal(t, models.NodeStatusProvisioning, ns[0].Status)

	restarted := NewK3sService(f.db, logger.Default(), f.agent)
	restarted.pollInterval = time.Millisecond
	t.Cleanup(restarted.Close)
	f.installed(true)
	restarted.Resume()
	restarted.Wait()
	c, ns = f.reload(t)
	assert.Equal(t, models.ClusterStatusActive, c.Status)
	assert.Equal(t, models.NodeStatusReady, ns[0].Status)
}

// A restart also resumes extra servers that were still joining, and the planned
// nodes that had not been started yet.
func TestK3s_ResumeCarriesOnWithServersAndPlannedNodes(t *testing.T) {
	f := newK3sFixture(t)
	first := f.addNode(t, "server1", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)
	_, err := f.k3s.Bootstrap(f.cluster.ID, first.ID, "", true)
	require.NoError(t, err)
	f.k3s.Wait()

	joining := f.addNode(t, "server2", "10.0.0.11", "02:00:00:00:00:11")
	require.NoError(t, f.db.DB().Model(joining).Updates(map[string]interface{}{
		"cluster_id": f.cluster.ID, "role": models.NodeRoleMaster, "status": models.NodeStatusProvisioning}).Error)
	late := f.addNode(t, "worker1", "10.0.0.12", "02:00:00:00:00:12")
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).
		Update("planned_nodes", `[{"node_id":`+fmt.Sprint(late.ID)+`,"role":"worker"}]`).Error)

	f.installed(false)
	f.k3s.Resume()
	f.k3s.Wait()

	c, ns := f.reload(t)
	for _, n := range ns {
		assert.Equal(t, models.NodeStatusReady, n.Status, n.Name)
	}
	assert.Empty(t, c.PlannedNodes, "each planned node leaves the plan once started")
	assert.Equal(t, f.cluster.ID, *ns[2].ClusterID)
}

// A plan copied before the cluster was deleted is not carried out afterwards.
func TestK3s_PlannedNodeNotStartedAfterClusterDeleted(t *testing.T) {
	f := newK3sFixture(t)
	first := f.addNode(t, "server1", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)
	_, err := f.k3s.Bootstrap(f.cluster.ID, first.ID, "", true)
	require.NoError(t, err)
	f.k3s.Wait()
	f.runs(first, "v1.31.4+k3s1")

	s2 := f.addNode(t, "server2", "10.0.0.11", "02:00:00:00:00:11")
	s3 := f.addNode(t, "server3", "10.0.0.12", "02:00:00:00:00:12")
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("planned_nodes",
		fmt.Sprintf(`[{"node_id":%d,"role":"master"},{"node_id":%d,"role":"master"}]`, s2.ID, s3.ID)).Error)
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()
	before := len(f.agent.installs)

	f.k3s.Resume() // starts server2 and waits for it
	require.Eventually(t, func() bool {
		f.agent.mu.Lock()
		defer f.agent.mu.Unlock()
		return len(f.agent.installs) == before+1
	}, 2*time.Second, time.Millisecond)

	// The cluster is deleted while the plan is half done; its nodes are released.
	require.NoError(t, f.db.DB().Model(&models.Node{}).Where("1 = 1").Update("cluster_id", nil).Error)
	require.NoError(t, f.db.DB().Delete(&models.Cluster{}, f.cluster.ID).Error)
	f.installed(false)
	f.k3s.Wait()

	assert.Len(t, f.agent.installs, before+1, "the second planned server is not started")
	var got models.Node
	require.NoError(t, f.db.DB().First(&got, s3.ID).Error)
	assert.Nil(t, got.ClusterID)
}

func TestK3s_NewClusterGetsTheTestedDefaultVersion(t *testing.T) {
	f := newK3sFixture(t)
	master := f.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f.installed(true)
	_, err := f.k3s.Bootstrap(f.cluster.ID, master.ID, "", false)
	require.NoError(t, err)
	f.k3s.Wait()
	assert.Equal(t, DefaultK3sVersion, f.agent.installs[0].Version, "no version chosen: the tested one, not whatever stable is today")

	// One chosen when the cluster was defined, or now, wins.
	f2 := newK3sFixture(t)
	m2 := f2.addNode(t, "master", "10.0.0.10", "02:00:00:00:00:10")
	f2.installed(true)
	require.NoError(t, f2.db.DB().Model(&models.Cluster{}).Where("id = ?", f2.cluster.ID).Update("version", "v1.35.12+k3s1").Error)
	_, err = f2.k3s.Bootstrap(f2.cluster.ID, m2.ID, "", false)
	require.NoError(t, err)
	f2.k3s.Wait()
	assert.Equal(t, "v1.35.12+k3s1", f2.agent.installs[0].Version)
}

// A node that joins later gets what the servers run now, not what was saved and
// not whatever stable is today; the lowest when the servers differ.
func TestK3s_JoiningNodesUseWhatTheServersRunNow(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	f.runs(master, "v1.34.13+k3s1") // upgraded by hand since it was saved
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Updates(map[string]interface{}{"ha": true}).Error)
	second := f.addNode(t, "server2", "10.0.0.11", "02:00:00:00:00:11")
	require.NoError(t, f.db.DB().Model(second).Updates(map[string]interface{}{"cluster_id": f.cluster.ID, "role": models.NodeRoleMaster}).Error)
	f.runs(second, "v1.34.9+k3s1") // not upgraded yet: the lowest

	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()
	require.NoError(t, f.nodes.Provision(worker.ID, f.cluster.ID))
	f.installed(false)
	f.k3s.Wait()

	assert.Equal(t, "v1.34.9+k3s1", f.agent.installs[len(f.agent.installs)-1].Version)
	c, _ := f.reload(t)
	assert.Equal(t, "v1.34.9+k3s1", c.Version, "and the cluster remembers it")
}

// A cluster from before versions were recorded has none saved: it is read from a
// live server when the first node joins.
func TestK3s_AClusterWithNoSavedVersionGetsOneAtJoin(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("version", "").Error)
	f.runs(master, "v1.35.1+k3s1")
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()
	require.NoError(t, f.nodes.Provision(worker.ID, f.cluster.ID))
	f.installed(false)
	f.k3s.Wait()
	assert.Equal(t, "v1.35.1+k3s1", f.agent.installs[len(f.agent.installs)-1].Version)
	c, _ := f.reload(t)
	assert.Equal(t, "v1.35.1+k3s1", c.Version)
}

// If no server answers, the join stops with a clear message and starts nothing.
func TestK3s_JoinStopsWhenNoServerReportsItsVersion(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	f.agent.mu.Lock()
	delete(f.agent.versions, master.ID)
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_NOT_INSTALLED}
	f.agent.mu.Unlock()
	worker := f.addNode(t, "worker", "10.0.0.20", "02:00:00:00:00:20")
	before := len(f.agent.installs)

	err := f.nodes.Provision(worker.ID, f.cluster.ID)
	require.Error(t, err)
	assert.True(t, IsConflict(err))
	assert.Contains(t, err.Error(), "none of cluster")
	assert.Len(t, f.agent.installs, before, "nothing was installed on a guess")
	got, _ := f.nodes.GetByID(worker.ID, false)
	assert.Nil(t, got.ClusterID, "the node is not left half-assigned")
}

func TestCompareK3sVersions(t *testing.T) {
	assert.Equal(t, -1, compareK3sVersions("v1.34.9+k3s1", "v1.34.13+k3s1"), "9 is older than 13, not newer as text")
	assert.Equal(t, 1, compareK3sVersions("v1.35.0+k3s1", "v1.34.13+k3s2"))
	assert.Equal(t, -1, compareK3sVersions("v1.34.13+k3s1", "v1.34.13+k3s2"))
	assert.Equal(t, 0, compareK3sVersions("v1.34.13+k3s1", "v1.34.13+k3s1"))
	assert.Equal(t, -1, compareK3sVersions("garbage", "v1.34.13+k3s1"), "an unreadable version counts as the oldest")
}

// addServer adds a second server to the cluster, running the given version.
func (f *k3sFixture) addServer(t *testing.T, name, ip, mac, version string) *models.Node {
	t.Helper()
	n := f.addNode(t, name, ip, mac)
	require.NoError(t, f.db.DB().Model(n).Updates(map[string]interface{}{"cluster_id": f.cluster.ID, "role": models.NodeRoleMaster, "status": models.NodeStatusReady}).Error)
	f.runs(n, version)
	return n
}

func (f *k3sFixture) joinWorker(t *testing.T, name, ip, mac string) error {
	t.Helper()
	w := f.addNode(t, name, ip, mac)
	f.agent.mu.Lock()
	f.agent.status = &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLING}
	f.agent.mu.Unlock()
	return f.nodes.Provision(w.ID, f.cluster.ID)
}

// A server that reports something that is not a K3s release is treated as having
// given no answer. It is never picked as the version, never saved, and so cannot
// break every later join.
func TestK3s_AJunkVersionFromOneServerIsIgnored(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	f.runs(master, "v1.34.13+k3s1")
	f.addServer(t, "server2", "10.0.0.11", "02:00:00:00:00:11", "not-a-version; rm -rf /")
	before := len(f.agent.installs)

	// The junk server counts as silent, and the saved version (set at bootstrap)
	// bounds it, so the join goes ahead at a real version.
	require.NoError(t, f.joinWorker(t, "worker", "10.0.0.20", "02:00:00:00:00:20"))
	f.installed(false)
	f.k3s.Wait()
	req := f.agent.installs[before]
	assert.Regexp(t, k3sVersionPattern, req.Version)
	c, _ := f.reload(t)
	assert.Regexp(t, k3sVersionPattern, c.Version, "junk is never saved on the cluster")

	// With nothing saved to bound it, it is refused instead.
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("version", "").Error)
	err := f.joinWorker(t, "worker2", "10.0.0.21", "02:00:00:00:00:21")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server2")
}

// An installed server that errors might be the oldest. The cluster's saved
// version bounds it, so replacing a dead server still works; with nothing saved
// the join is refused and names it.
func TestK3s_ASilentServerIsBoundedBySavedVersionOrRefused(t *testing.T) {
	f := newK3sFixture(t)
	master := bootstrapped(t, f)
	f.runs(master, "v1.34.13+k3s1")
	old := f.addServer(t, "old-server", "10.0.0.11", "02:00:00:00:00:11", "v1.34.9+k3s1")
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("version", "v1.34.9+k3s1").Error)
	f.agent.mu.Lock()
	f.agent.errs = map[uint]error{old.ID: errors.New("connection refused")}
	f.agent.mu.Unlock()
	before := len(f.agent.installs)

	require.NoError(t, f.joinWorker(t, "worker", "10.0.0.20", "02:00:00:00:00:20"))
	f.installed(false)
	f.k3s.Wait()
	assert.Equal(t, "v1.34.9+k3s1", f.agent.installs[before].Version, "the saved version bounds the server that did not answer")

	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("version", "").Error)
	before = len(f.agent.installs)
	err := f.joinWorker(t, "worker2", "10.0.0.21", "02:00:00:00:00:21")
	require.Error(t, err)
	assert.True(t, IsConflict(err))
	assert.Contains(t, err.Error(), "old-server")
	assert.Len(t, f.agent.installs, before, "nothing is installed on a guess")
}

// Two simultaneous bootstraps can both pass the status checks. Only one takes
// the cluster; the other does not run and does not mark the cluster failed.
func TestK3s_OnlyOneBootstrapTakesTheCluster(t *testing.T) {
	f := newK3sFixture(t)
	first, err := f.k3s.claimBootstrap(f.cluster.ID)
	require.NoError(t, err)
	second, err := f.k3s.claimBootstrap(f.cluster.ID)
	require.NoError(t, err)
	assert.True(t, first)
	assert.False(t, second)
	c, _ := f.reload(t)
	assert.Equal(t, models.ClusterStatusProvisioning, c.Status)

	// A cluster whose install failed can be taken again; a running one cannot.
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("status", models.ClusterStatusFailed).Error)
	again, err := f.k3s.claimBootstrap(f.cluster.ID)
	require.NoError(t, err)
	assert.True(t, again)
	require.NoError(t, f.db.DB().Model(&models.Cluster{}).Where("id = ?", f.cluster.ID).Update("status", models.ClusterStatusActive).Error)
	running, err := f.k3s.claimBootstrap(f.cluster.ID)
	require.NoError(t, err)
	assert.False(t, running)
}

func TestClusterService_ANameCanBeUsedAgainAfterTheClusterIsDeleted(t *testing.T) {
	f := newK3sFixture(t)
	clusters := NewClusterService(f.db, logger.Default())
	first, err := clusters.Create(CreateClusterRequest{Name: "homelab"})
	require.NoError(t, err)
	_, err = clusters.Create(CreateClusterRequest{Name: "homelab"})
	assert.True(t, IsAlreadyExists(err), "a live cluster still holds its name")
	require.NoError(t, clusters.Delete(first.ID))

	again, err := clusters.Create(CreateClusterRequest{Name: "homelab"})
	require.NoError(t, err, "a failed build is deleted and built again under the same name")
	assert.NotEqual(t, first.ID, again.ID)
}
