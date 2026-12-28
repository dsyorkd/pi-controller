//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// lifeAgent stands in for node agents: nodes in down do not answer.
type lifeAgent struct {
	mu      sync.Mutex
	down    map[string]bool
	gone    map[string]bool // nodes whose K3s has been uninstalled
	removed []string
}

func (a *lifeAgent) setDown(name string, v bool) { a.mu.Lock(); a.down[name] = v; a.mu.Unlock() }

func (a *lifeAgent) InstallK3s(context.Context, *models.Node, *pb.InstallK3SRequest) error {
	return nil
}

func (a *lifeAgent) UninstallK3s(_ context.Context, n *models.Node) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removed = append(a.removed, n.Name)
	a.gone[n.Name] = true
	return nil
}

func (a *lifeAgent) K3sStatus(_ context.Context, n *models.Node, _ bool) (*pb.GetK3SStatusResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down[n.Name] {
		return nil, errors.New("agent down")
	}
	if a.gone[n.Name] {
		return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_NOT_INSTALLED}, nil
	}
	return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_INSTALLED}, nil
}

func (a *lifeAgent) removedNodes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.removed...)
}

// testClock is the watcher's wall and steady clock in these tests: it moves only when a test says so. The watcher
// measures silence on its steady clock, so a test cannot fake silence by editing a saved last-seen time.
type testClock struct {
	start  time.Time
	offset atomic.Int64
}

func (c *testClock) wall() time.Time         { return c.start.Add(time.Duration(c.offset.Load())) }
func (c *testClock) steady() time.Duration   { return time.Duration(c.offset.Load()) }
func (c *testClock) advance(d time.Duration) { c.offset.Add(int64(d)) }

type lifeEnv struct {
	clock   *testClock
	t       *testing.T
	srv     *api.Server
	db      *storage.Database
	agent   *lifeAgent
	kube    kubernetes.Interface
	dyn     dynamic.Interface
	cluster *models.Cluster
	nodeSeq int
}

var piNodes = schema.GroupVersionResource{Group: "pi-controller.io", Version: "v1alpha1", Resource: "pinodes"}

func newLifeEnv(t *testing.T) *lifeEnv {
	t.Helper()
	path := os.Getenv("E2E_KUBECONFIG")
	if path == "" {
		t.Skip("E2E_KUBECONFIG is not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	rc, err := clientcmd.RESTConfigFromKubeConfig(raw)
	require.NoError(t, err)
	kube, err := kubernetes.NewForConfig(rc)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(rc)
	require.NoError(t, err)

	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	agent := &lifeAgent{down: map[string]bool{}, gone: map[string]bool{}}
	// The real Kubernetes connection, but with a drain that gives up quickly: the
	// stand-in nodes below have no kubelet, so their pods never finish stopping.
	kubeNodes := func(kc []byte) (services.KubeNodeManager, error) {
		c, err := k8s.NewClientFromKubeconfig(kc, logrus.New())
		if err != nil {
			return nil, err
		}
		c.SetDrainTimeout(4 * time.Second)
		return c, nil
	}
	clock := &testClock{start: time.Now()}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db,
		api.WithK3sAgent(agent), api.WithKubeNodes(kubeNodes), api.WithAgentGrace(10*time.Minute),
		api.WithAgentClocksForTests(clock.wall, clock.steady, time.Hour)) // an hour: the passes below are minutes apart

	cluster := &models.Cluster{Name: "e2e-life", Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString(raw)}
	require.NoError(t, db.DB().Create(cluster).Error)
	return &lifeEnv{clock: clock, t: t, srv: srv, db: db, agent: agent, kube: kube, dyn: dyn, cluster: cluster}
}

// addNode registers a node in the controller and a matching stand-in Node in
// K3s, with the password record K3s keeps for it and one pod bound to it.
func (e *lifeEnv) addNode(name string, role models.NodeRole) *models.Node {
	e.t.Helper()
	e.nodeSeq++
	ctx := context.Background()
	cid := e.cluster.ID
	n := &models.Node{Name: name, NodeName: name, IPAddress: "10.99.0.1", MACAddress: fmt.Sprintf("02:00:00:99:00:%02x", e.nodeSeq), AgentToken: "tok-" + name,
		Status: models.NodeStatusReady, Role: role, ClusterID: &cid}
	require.NoError(e.t, e.db.DB().Create(n).Error)

	_, err := e.kube.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	require.NoError(e.t, err)
	_, err = e.kube.CoreV1().Secrets("kube-system").Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + ".node-password.k3s"}}, metav1.CreateOptions{})
	require.NoError(e.t, err)
	e.t.Cleanup(func() {
		_ = e.kube.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{})
		_ = e.kube.CoreV1().Secrets("kube-system").Delete(ctx, name+".node-password.k3s", metav1.DeleteOptions{})
		_ = e.dyn.Resource(piNodes).Delete(ctx, name, metav1.DeleteOptions{})
	})
	return n
}

func (e *lifeEnv) addPod(name, node string) {
	e.t.Helper()
	f := false
	_, err := e.kube.CoreV1().Pods("default").Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PodSpec{
			NodeName: node, AutomountServiceAccountToken: &f,
			Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.9", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"cpu": resource.MustParse("10m"), "memory": resource.MustParse("8Mi"), "ephemeral-storage": resource.MustParse("16Mi")},
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("50m"), "memory": resource.MustParse("16Mi"), "ephemeral-storage": resource.MustParse("32Mi")},
			}}},
		},
	}, metav1.CreateOptions{})
	require.NoError(e.t, err)
	e.t.Cleanup(func() {
		_ = e.kube.CoreV1().Pods("default").Delete(context.Background(), name, metav1.DeleteOptions{GracePeriodSeconds: new(int64)})
	})
}

func (e *lifeEnv) nodeExists(name string) bool {
	_, err := e.kube.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

func (e *lifeEnv) passwordExists(name string) bool {
	_, err := e.kube.CoreV1().Secrets("kube-system").Get(context.Background(), name+".node-password.k3s", metav1.GetOptions{})
	return err == nil
}

func (e *lifeEnv) piNodePhase(name string) string {
	u, err := e.dyn.Resource(piNodes).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	phase, _, _ := unstructuredString(u.Object, "status", "phase")
	return phase
}

func unstructuredString(obj map[string]interface{}, path ...string) (string, bool, error) {
	cur := obj
	for i, p := range path {
		v, ok := cur[p]
		if !ok {
			return "", false, nil
		}
		if i == len(path)-1 {
			s, ok := v.(string)
			return s, ok, nil
		}
		next, ok := v.(map[string]interface{})
		if !ok {
			return "", false, nil
		}
		cur = next
	}
	return "", false, nil
}

// pass lets d of the watcher's time go by and runs one pass of it.
func (e *lifeEnv) pass(ctx context.Context, d time.Duration) {
	e.t.Helper()
	e.clock.advance(d)
	e.srv.CheckAgents(ctx)
}

func (e *lifeEnv) call(method, path, node, token string, body interface{}) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		require.NoError(e.t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if node != "" {
		req.Header.Set("X-Pi-Node", node)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = nextClientAddr()
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	return rec
}

func (e *lifeEnv) reload(id uint) models.Node {
	var n models.Node
	require.NoError(e.t, e.db.DB().Unscoped().First(&n, id).Error)
	return n
}

func TestAgentLifecycleAgainstRealK3s(t *testing.T) {
	e := newLifeEnv(t)
	ctx := context.Background()

	server := e.addNode("e2e-srv", models.NodeRoleMaster)
	silent := e.addNode("e2e-silent", models.NodeRoleWorker)
	upgrading := e.addNode("e2e-upgrading", models.NodeRoleWorker)
	leaving := e.addNode("e2e-leaving", models.NodeRoleWorker)
	e.addPod("e2e-silent-pod", "e2e-silent")

	e.srv.CheckAgents(ctx)
	t.Run("every node gets a PiNode in the cluster", func(t *testing.T) {
		for _, n := range []string{"e2e-srv", "e2e-silent", "e2e-upgrading", "e2e-leaving"} {
			assert.Equal(t, "Healthy", e.piNodePhase(n), n)
		}
		crd, err := e.dyn.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}).
			Get(ctx, "pinodes.pi-controller.io", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "pinodes.pi-controller.io", crd.GetName())
	})

	e.agent.setDown("e2e-silent", true)
	e.agent.setDown("e2e-upgrading", true)

	t.Run("upgrade mode keeps a quiet node", func(t *testing.T) {
		rec := e.call("POST", "/api/v1/agent/maintenance", "e2e-upgrading", "tok-e2e-upgrading", map[string]string{"duration": "30m"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		e.pass(ctx, 5*time.Minute) // both agents are down; this is the first pass that finds them silent
		assert.True(t, e.nodeExists("e2e-upgrading"))
		assert.NotNil(t, e.reload(upgrading.ID).ClusterID)
		assert.Equal(t, "Upgrading", e.piNodePhase("e2e-upgrading"))
	})

	t.Run("a node that stays silent is drained, deleted and unlinked", func(t *testing.T) {
		assert.True(t, e.nodeExists("e2e-silent"), "five minutes of silence is inside the grace period")
		e.pass(ctx, 6*time.Minute) // eleven minutes in all, past the ten-minute grace

		assert.False(t, e.nodeExists("e2e-silent"), "node deleted from Kubernetes")
		assert.False(t, e.passwordExists("e2e-silent"), "K3s node password removed so the name can rejoin")
		assert.Equal(t, "", e.piNodePhase("e2e-silent"), "PiNode removed")
		pod, err := e.kube.CoreV1().Pods("default").Get(ctx, "e2e-silent-pod", metav1.GetOptions{})
		if err == nil {
			assert.NotNil(t, pod.DeletionTimestamp, "its pod was evicted")
		} else {
			assert.True(t, apierrors.IsNotFound(err))
		}
		got := e.reload(silent.ID)
		assert.Nil(t, got.ClusterID)
		assert.Equal(t, models.NodeStatusDiscovered, got.Status)
		assert.True(t, got.K3sCleanupPending)
		assert.True(t, e.nodeExists("e2e-srv"), "the others are untouched")
		assert.True(t, e.nodeExists("e2e-upgrading"), "a node in upgrade mode is kept past the grace period")
		assert.NotNil(t, e.reload(upgrading.ID).ClusterID)
	})

	t.Run("a deliberate uninstall removes the node at once", func(t *testing.T) {
		rec := e.call("POST", "/api/v1/agent/uninstall", "e2e-leaving", "tok-e2e-leaving", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, e.nodeExists("e2e-leaving"))
		assert.Eventually(t, func() bool { return !e.passwordExists("e2e-leaving") }, 10*time.Second, 200*time.Millisecond, "node password removed")
		assert.Contains(t, e.agent.removedNodes(), "e2e-leaving", "K3s removed through the agent")
		var n models.Node
		assert.Error(t, e.db.DB().First(&n, leaving.ID).Error, "gone from the fleet")
	})

	t.Run("a server cannot be uninstalled out from under its cluster", func(t *testing.T) {
		rec := e.call("POST", "/api/v1/agent/uninstall", "e2e-srv", "tok-e2e-srv", nil)
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.True(t, e.nodeExists("e2e-srv"))
		assert.NotNil(t, e.reload(server.ID).ClusterID)
	})

	t.Run("deleting the cluster stops K3s everywhere and frees the nodes", func(t *testing.T) {
		rec := e.call("DELETE", "/api/v1/clusters/"+itoa(e.cluster.ID), "", "", nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.Eventually(t, func() bool {
			removed := e.agent.removedNodes()
			return contains(removed, "e2e-srv") && contains(removed, "e2e-upgrading")
		}, 10*time.Second, 200*time.Millisecond, "K3s uninstalled on the server too")
		for _, id := range []uint{server.ID, upgrading.ID} {
			assert.Nil(t, e.reload(id).ClusterID)
		}
	})
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func itoa(n uint) string {
	b, _ := json.Marshal(n)
	return string(b)
}
