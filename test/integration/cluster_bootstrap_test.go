package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// installedAgent pretends every node finishes installing K3s at once.
type installedAgent struct {
	mu       sync.Mutex
	installs []*pb.InstallK3SRequest
}

func (a *installedAgent) InstallK3s(_ context.Context, _ *models.Node, req *pb.InstallK3SRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.installs = append(a.installs, req)
	return nil
}
func (a *installedAgent) UninstallK3s(context.Context, *models.Node) error { return nil }
func (a *installedAgent) K3sStatus(_ context.Context, _ *models.Node, _ bool) (*pb.GetK3SStatusResponse, error) {
	return &pb.GetK3SStatusResponse{
		Phase: pb.K3SPhase_K3S_PHASE_INSTALLED, Version: "v1.31.4+k3s1",
		NodeToken: "K10tok::server:x", Kubeconfig: "server: https://127.0.0.1:6443\n",
	}, nil
}

// newTestDB opens an in-memory database for the test.
func newTestDB(t *testing.T) (*storage.Database, *logger.Logger) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db, log
}

// newBootstrapServer is a REST server whose K3s agent is a fake that always succeeds.
func newBootstrapServer(t *testing.T) (*storage.Database, *api.Server, *installedAgent) {
	t.Helper()
	db, log := newTestDB(t)
	agent := &installedAgent{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithK3sAgent(agent))
	return db, srv, agent
}

// An operator bootstraps a cluster on a node and then provisions a worker into
// it, entirely through the REST API.
func TestClusterBootstrapAndProvisionOverREST(t *testing.T) {
	db, srv, agent := newBootstrapServer(t)

	master := &models.Node{Name: "m", IPAddress: "10.1.0.1", MACAddress: "02:00:00:00:01:01", AgentToken: "a"}
	worker := &models.Node{Name: "w", IPAddress: "10.1.0.2", MACAddress: "02:00:00:00:01:02", AgentToken: "b"}
	require.NoError(t, db.DB().Create(master).Error)
	require.NoError(t, db.DB().Create(worker).Error)

	rec := postJSON(t, srv, "/api/v1/clusters", map[string]string{"name": "lab"}, "")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var cluster models.Cluster
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cluster))
	base := "/api/v1/clusters/" + strconv.Itoa(int(cluster.ID))

	// A worker cannot join before the cluster has a server
	rec = postJSON(t, srv, "/api/v1/nodes/"+strconv.Itoa(int(worker.ID))+"/provision", map[string]uint{"cluster_id": cluster.ID}, "")
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	rec = postJSON(t, srv, base+"/bootstrap", map[string]uint{"node_id": master.ID}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "K10tok", "the node token never leaves the controller")

	require.Eventually(t, func() bool {
		var c models.Cluster
		return db.DB().First(&c, cluster.ID).Error == nil && c.Status == models.ClusterStatusActive
	}, 15*time.Second, 50*time.Millisecond)

	rec = postJSON(t, srv, "/api/v1/nodes/"+strconv.Itoa(int(worker.ID))+"/provision", map[string]uint{"cluster_id": cluster.ID}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	agent.mu.Lock()
	require.Len(t, agent.installs, 2)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_AGENT, agent.installs[1].Role)
	assert.Equal(t, "https://10.1.0.1:6443", agent.installs[1].ServerUrl)
	agent.mu.Unlock()

	req := httptest.NewRequest("GET", base, nil)
	got := httptest.NewRecorder()
	srv.Router().ServeHTTP(got, req)
	assert.Equal(t, http.StatusOK, got.Code)
	assert.Contains(t, got.Body.String(), `"status":"active"`)
	assert.NotContains(t, got.Body.String(), "K10tok")
}

type staticInspector struct{ info *k8s.ClusterInfo }

func (s staticInspector) GetClusterInfo(context.Context) (*k8s.ClusterInfo, error) {
	return s.info, nil
}

// The live Kubernetes view is served from the cluster's own API.
func TestClusterKubernetesEndpoint(t *testing.T) {
	db, log := newTestDB(t)

	factory := func([]byte) (services.KubeInspector, error) {
		return staticInspector{&k8s.ClusterInfo{Version: "v1.31.4+k3s1", TotalNodes: 2, ReadyNodes: 2}}, nil
	}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithK3sAgent(&installedAgent{}), api.WithKubeInspector(factory))

	c := &models.Cluster{Name: "live", Status: models.ClusterStatusActive, KubeConfig: "a2M="}
	require.NoError(t, db.DB().Create(c).Error)

	req := httptest.NewRequest("GET", "/api/v1/clusters/"+strconv.Itoa(int(c.ID))+"/kubernetes", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"ready_nodes":2`)
}

// A multi-server cluster: bootstrap with ha, then add a second control plane server by REST.
func TestHAClusterOverREST(t *testing.T) {
	db, srv, agent := newBootstrapServer(t)

	s1 := &models.Node{Name: "s1", IPAddress: "10.2.0.1", MACAddress: "02:00:00:00:02:01", AgentToken: "a"}
	s2 := &models.Node{Name: "s2", IPAddress: "10.2.0.2", MACAddress: "02:00:00:00:02:02", AgentToken: "b"}
	require.NoError(t, db.DB().Create(s1).Error)
	require.NoError(t, db.DB().Create(s2).Error)

	rec := postJSON(t, srv, "/api/v1/clusters", map[string]string{"name": "ha"}, "")
	require.Equal(t, http.StatusCreated, rec.Code)
	var cluster models.Cluster
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cluster))
	base := "/api/v1/clusters/" + strconv.Itoa(int(cluster.ID))

	rec = postJSON(t, srv, base+"/bootstrap", map[string]interface{}{"node_id": s1.ID, "ha": true}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		var c models.Cluster
		return db.DB().First(&c, cluster.ID).Error == nil && c.Status == models.ClusterStatusActive
	}, 15*time.Second, 50*time.Millisecond)

	rec = postJSON(t, srv, "/api/v1/nodes/"+strconv.Itoa(int(s2.ID))+"/provision", map[string]interface{}{"cluster_id": cluster.ID, "role": "master"}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	agent.mu.Lock()
	defer agent.mu.Unlock()
	require.Len(t, agent.installs, 2)
	assert.True(t, agent.installs[0].ClusterInit)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, agent.installs[1].Role)
	assert.Equal(t, "https://10.2.0.1:6443", agent.installs[1].ServerUrl)

	var c models.Cluster
	require.NoError(t, db.DB().First(&c, cluster.ID).Error)
	assert.True(t, c.HA)
}

// refusingAgent is installedAgent that refuses to start K3s on the nodes named in refuse, until they are let off.
type refusingAgent struct {
	installedAgent
	refuse map[string]bool
}

func (a *refusingAgent) InstallK3s(ctx context.Context, n *models.Node, req *pb.InstallK3SRequest) error {
	a.mu.Lock()
	refused := a.refuse[n.Name]
	a.mu.Unlock()
	if refused {
		return assert.AnError
	}
	return a.installedAgent.InstallK3s(ctx, n, req)
}

// The web page creates a cluster with all its nodes and start set, then only watches. The controller starts the first
// server, joins the other server and then the workers by itself, so closing the page loses nothing; a node that cannot
// join is marked failed and can be sent again on its own.
func TestClusterBuildCarriesOnWithoutThePage(t *testing.T) {
	db, log := newTestDB(t)
	agent := &refusingAgent{refuse: map[string]bool{"w2": true}}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, api.WithK3sAgent(agent))

	var ids []uint
	for i, name := range []string{"s1", "s2", "w1", "w2"} {
		n := &models.Node{Name: name, IPAddress: "10.3.0." + strconv.Itoa(i+1), MACAddress: "02:00:00:00:03:0" + strconv.Itoa(i+1), AgentToken: "t" + name}
		require.NoError(t, db.DB().Create(n).Error)
		ids = append(ids, n.ID)
	}
	body := map[string]interface{}{
		"name": "built", "start": true,
		"nodes": []map[string]interface{}{
			{"node_id": ids[0], "role": "master"}, {"node_id": ids[1], "role": "master"},
			{"node_id": ids[2], "role": "worker"}, {"node_id": ids[3], "role": "worker"},
		},
	}
	rec := postJSON(t, srv, "/api/v1/clusters", body, "")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var cluster models.Cluster
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cluster))

	// Nothing more is sent from here: the plan empties and the nodes end up in the cluster or failed.
	require.Eventually(t, func() bool {
		var c models.Cluster
		var w2 models.Node
		return db.DB().First(&c, cluster.ID).Error == nil && c.Status == models.ClusterStatusActive && len(c.PlannedNodes) == 0 &&
			db.DB().First(&w2, ids[3]).Error == nil && w2.Status == models.NodeStatusFailed
	}, 30*time.Second, 50*time.Millisecond, "the controller carries the plan out")
	for _, id := range ids[:3] {
		var n models.Node
		require.NoError(t, db.DB().First(&n, id).Error)
		require.NotNil(t, n.ClusterID)
		assert.Equal(t, cluster.ID, *n.ClusterID)
	}
	agent.mu.Lock()
	require.Len(t, agent.installs, 3, "first server, second server and one worker; the refused node was not counted")
	assert.True(t, agent.installs[0].ClusterInit)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, agent.installs[1].Role)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_AGENT, agent.installs[2].Role)
	agent.refuse["w2"] = false
	agent.mu.Unlock()

	// "Try again" for the failed node, as the page sends it.
	rec = postJSON(t, srv, "/api/v1/nodes/"+strconv.Itoa(int(ids[3]))+"/provision", map[string]interface{}{"cluster_id": cluster.ID, "role": "worker"}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	agent.mu.Lock()
	defer agent.mu.Unlock()
	assert.Len(t, agent.installs, 4)
}
