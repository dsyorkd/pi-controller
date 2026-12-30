//go:build e2e

// Package e2e drives the controller against a real K3s cluster. CI starts the
// cluster and sets E2E_KUBECONFIG (a kubeconfig file) and E2E_CHART_ADDR (host:port
// of a server holding test/e2e/testdata/demo-chart packaged with `helm package`).
package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// noAgent stands in for node agents: this test uses a cluster that already runs.
type noAgent struct{}

func (noAgent) InstallK3s(context.Context, *models.Node, *pb.InstallK3SRequest) error { return nil }
func (noAgent) UninstallK3s(context.Context, *models.Node) error                      { return nil }
func (noAgent) K3sStatus(context.Context, *models.Node, bool) (*pb.GetK3SStatusResponse, error) {
	return &pb.GetK3SStatusResponse{}, nil
}

type env struct {
	t    *testing.T
	srv  *api.Server
	base string
}

func setup(t *testing.T) (*env, string) {
	t.Helper()
	kubeconfig := os.Getenv("E2E_KUBECONFIG")
	chartAddr := os.Getenv("E2E_CHART_ADDR")
	if kubeconfig == "" || chartAddr == "" {
		t.Skip("E2E_KUBECONFIG and E2E_CHART_ADDR are not set")
	}
	chartURL := (&url.URL{Scheme: "http", Host: chartAddr, Path: "/demo-0.1.0.tgz"}).String()
	raw, err := os.ReadFile(kubeconfig)
	require.NoError(t, err)

	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, api.WithK3sAgent(noAgent{}), api.WithNetworkAgent(noNetworkAgent{}))

	c := &models.Cluster{Name: "e2e", Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString(raw)}
	require.NoError(t, db.DB().Create(c).Error)
	return &env{t: t, srv: srv, base: "/api/v1/clusters/" + strconv.Itoa(int(c.ID))}, chartURL
}

func (e *env) do(method, path string, body interface{}) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		require.NoError(e.t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, e.base+path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = nextClientAddr() // a fresh address per call: the rate limiter exempts nobody, and polling would trip it
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	return rec
}

func (e *env) list(path string) []map[string]interface{} {
	rec := e.do("GET", path, nil)
	require.Equal(e.t, http.StatusOK, rec.Code, path+": "+rec.Body.String())
	var out struct {
		Data []map[string]interface{} `json:"data"`
	}
	require.NoError(e.t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Data
}

func (e *env) eventually(what string, d time.Duration, ok func() bool) {
	e.t.Helper()
	require.Eventually(e.t, ok, d, 2*time.Second, what)
}

func names(items []map[string]interface{}) []string {
	var out []string
	for _, it := range items {
		out = append(out, it["name"].(string))
	}
	return out
}

func (e *env) apply(manifest string) *httptest.ResponseRecorder {
	return e.do("POST", "/k8s/apply", map[string]string{"manifest": manifest, "namespace": "e2e"})
}

// brokenChart points at a port nothing listens on, so fetching the chart fails.
var brokenChart = (&url.URL{Scheme: "http", Host: "127.0.0.1:9", Path: "/missing-0.1.0.tgz"}).String()

const demoNamespace = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: e2e\n"

func deployment(replicas string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: e2e\nspec:\n  replicas: " + replicas + "\n" +
		"  selector:\n    matchLabels: {app: web}\n  template:\n    metadata:\n      labels: {app: web}\n    spec:\n      automountServiceAccountToken: false\n      containers:\n        - name: pause\n          image: registry.k8s.io/pause:3.9\n          resources:\n            requests: {cpu: 10m, memory: 8Mi, ephemeral-storage: 16Mi}\n            limits: {cpu: 50m, memory: 16Mi, ephemeral-storage: 32Mi}\n"
}

func TestExplorerAgainstRealK3s(t *testing.T) {
	e, chartURL := setup(t)
	t.Run("kubeconfig", e.kubeconfig)
	t.Run("browse", e.browse)
	t.Run("logs", e.logs)
	t.Run("logs: live following", e.followLogs)
	t.Run("usage without metrics-server", e.usageWithoutMetricsServer)
	t.Run("describe node, workload and pod", e.describe)
	t.Run("apply and restart a pod", e.applyAndRestart)
	t.Run("objects: browse, scale, restart, cordon, delete", e.objects)
	t.Run("objects: secrets stay intact", e.secretsStayIntact)
	t.Run("objects: last-applied copy is not shown", e.lastAppliedCopyIsNotShown)
	t.Run("objects: generic delete guards", e.genericDeleteGuards)
	t.Run("objects: rejected secrets do not quote values", e.rejectedSecretsDoNotQuoteValues)
	t.Run("bad manifests", e.badManifests)
	t.Run("remove a project namespace", e.removeProjectNamespace)
	t.Run("failover lab manifest", e.failoverLab)
	t.Run("network map: cluster layer follows the cluster", e.networkLayer)
	t.Run("helm: K3s charts left alone", e.helmK3sChartsLeftAlone)
	t.Run("helm: broken chart", e.helmBrokenChart)
	t.Run("helm: good chart", func(t *testing.T) { e.helmGoodChart(t, chartURL) })
}

func (e *env) kubeconfig(t *testing.T) {
	rec := e.do("GET", "/kubeconfig", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "clusters:")
}

func (e *env) browse(t *testing.T) {
	assert.Contains(t, names(e.list("/k8s/namespaces")), "kube-system")
	assert.NotEmpty(t, e.list("/k8s/pods?namespace=kube-system"))
	assert.NotEmpty(t, e.list("/k8s/workloads?namespace=kube-system"))
	assert.NotEmpty(t, e.list("/k8s/services"))
}

func (e *env) logs(t *testing.T) {
	var pod string
	for _, p := range e.list("/k8s/pods?namespace=kube-system") {
		if strings.HasPrefix(p["name"].(string), "coredns") {
			pod = p["name"].(string)
		}
	}
	require.NotEmpty(t, pod, "coredns pod")
	rec := e.do("GET", "/k8s/pods/kube-system/"+pod+"/logs?tail=20", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotEmpty(t, rec.Body.String())
}

// followLogs streams a pod's log as server-sent events. A request without
// follow must end by itself with the end event; a following one stays open
// until the client goes away, so it is cut off by the request context.
func (e *env) followLogs(t *testing.T) {
	var pod string
	for _, p := range e.list("/k8s/pods?namespace=kube-system") {
		if strings.HasPrefix(p["name"].(string), "coredns") {
			pod = p["name"].(string)
		}
	}
	require.NotEmpty(t, pod, "coredns pod")
	path := e.base + "/k8s/pods/kube-system/" + pod + "/logs/stream?tail=10"

	stream := func(q string, wait time.Duration) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		req := httptest.NewRequest("GET", path+q, nil).WithContext(ctx)
		req.RemoteAddr = nextClientAddr()
		rec := httptest.NewRecorder()
		e.srv.Router().ServeHTTP(rec, req)
		return rec
	}

	once := stream("&follow=false", 60*time.Second)
	require.Equal(t, http.StatusOK, once.Code, once.Body.String())
	assert.Contains(t, once.Header().Get("Content-Type"), "text/event-stream")
	assert.Contains(t, once.Body.String(), "data: ")
	assert.Contains(t, once.Body.String(), "event: end")

	followed := stream("&follow=true", 5*time.Second)
	require.Equal(t, http.StatusOK, followed.Code, followed.Body.String())
	assert.Contains(t, followed.Body.String(), "data: ")

	both := stream("&follow=true&previous=true", 5*time.Second)
	assert.Equal(t, http.StatusBadRequest, both.Code)
}

// runningPods lists the ready, running pods of the e2e namespace.
func (e *env) runningPods() []map[string]interface{} {
	var out []map[string]interface{}
	for _, p := range e.list("/k8s/pods?namespace=e2e") {
		if p["status"] == "Running" && p["ready"] == "1/1" {
			out = append(out, p)
		}
	}
	return out
}

func (e *env) replacementFor(victim string) bool {
	rs := e.runningPods()
	if len(rs) != 2 {
		return false
	}
	for _, p := range rs {
		if p["name"] == victim {
			return false
		}
	}
	return true
}

func (e *env) applyAndRestart(t *testing.T) {
	rec := e.apply(demoNamespace + "---\n" + deployment("2"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	e.eventually("two running pods", 3*time.Minute, func() bool { return len(e.runningPods()) == 2 })

	victim := e.runningPods()[0]["name"].(string)
	require.Equal(t, http.StatusNoContent, e.do("DELETE", "/k8s/pods/e2e/"+victim, nil).Code)
	e.eventually("a replacement pod", 3*time.Minute, func() bool { return e.replacementFor(victim) })
}

func (e *env) badManifests(t *testing.T) {
	rec := e.apply("apiVersion: nope.example.com/v1\nkind: Widget\nmetadata:\n  name: w\n")
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "no resource type")

	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: before\n  namespace: e2e\n"
	rec = e.apply(cm + "---\n" + deployment(`"two"`))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "configmap/before", "the error names what was already applied")
}

// A project lives in a labelled namespace and is removed by deleting it; any other namespace is refused.
func (e *env) removeProjectNamespace(t *testing.T) {
	ns := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: pi-demo\n  labels:\n    pi-controller.io/project: demo\n"
	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\n  namespace: pi-demo\n"
	require.Equal(t, http.StatusOK, e.apply(ns+"---\n"+cm).Code)

	assert.Equal(t, http.StatusBadRequest, e.do("DELETE", "/k8s/namespaces/kube-system", nil).Code, "not made by a project")
	assert.Equal(t, http.StatusBadRequest, e.do("DELETE", "/k8s/namespaces/e2e", nil).Code, "applied without the project label")
	assert.Contains(t, names(e.list("/k8s/namespaces")), "kube-system")

	require.Equal(t, http.StatusAccepted, e.do("DELETE", "/k8s/namespaces/pi-demo", nil).Code)
	e.eventually("the project namespace is gone", 2*time.Minute, func() bool {
		return !contains(names(e.list("/k8s/namespaces")), "pi-demo")
	})
}

func (e *env) install(name, chart string) *httptest.ResponseRecorder {
	return e.do("POST", "/helm/releases", map[string]interface{}{"name": name, "chart": chart, "namespace": "e2e-helm", "create_namespace": true})
}

func (e *env) release(name string) map[string]interface{} {
	for _, r := range e.list("/helm/releases") {
		if r["name"] == name {
			return r
		}
	}
	return nil
}

func (e *env) releaseHas(name, status string) func() bool {
	return func() bool {
		r := e.release(name)
		return r != nil && r["status"] == status
	}
}

func (e *env) helmK3sChartsLeftAlone(t *testing.T) {
	assert.NotContains(t, names(e.list("/helm/releases")), "traefik")
	assert.Equal(t, http.StatusBadRequest, e.do("DELETE", "/helm/releases/traefik", nil).Code)
}

func (e *env) helmBrokenChart(t *testing.T) {
	require.Equal(t, http.StatusAccepted, e.install("broken", brokenChart).Code)
	e.eventually("broken chart reported failed", 4*time.Minute, e.releaseHas("broken", "failed"))
	assert.NotEmpty(t, e.release("broken")["message"])
	require.Equal(t, http.StatusNoContent, e.do("DELETE", "/helm/releases/broken", nil).Code)
}

func (e *env) helmGoodChart(t *testing.T, chartURL string) {
	require.Equal(t, http.StatusAccepted, e.install("demo", chartURL).Code)
	e.eventually("demo chart deployed", 5*time.Minute, e.releaseHas("demo", "deployed"))
	assert.Contains(t, names(e.list("/k8s/workloads?namespace=e2e-helm")), "demo-chart")
	require.Equal(t, http.StatusNoContent, e.do("DELETE", "/helm/releases/demo", nil).Code)
	e.eventually("demo chart removed", time.Minute, func() bool { return e.release("demo") == nil })
}

var clientSeq atomic.Int64

// nextClientAddr returns a distinct client address for each request, so the
// tests do not share one rate-limit budget.
func nextClientAddr() string {
	n := clientSeq.Add(1)
	return fmt.Sprintf("10.6.%d.%d:40000", (n>>8)&255, n&255)
}
