//go:build e2e

// Package e2e drives the controller against a real K3s cluster. CI starts the
// cluster and sets E2E_KUBECONFIG (a kubeconfig file) and E2E_CHART_URL (an
// http URL serving test/e2e/testdata/demo-chart packaged with `helm package`).
package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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
	chartURL := os.Getenv("E2E_CHART_URL")
	if kubeconfig == "" || chartURL == "" {
		t.Skip("E2E_KUBECONFIG and E2E_CHART_URL are not set")
	}
	raw, err := os.ReadFile(kubeconfig)
	require.NoError(t, err)

	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, api.WithK3sAgent(noAgent{}))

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

const demoNamespace = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: e2e\n"

func deployment(replicas string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: e2e\nspec:\n  replicas: " + replicas + "\n" +
		"  selector:\n    matchLabels: {app: web}\n  template:\n    metadata:\n      labels: {app: web}\n    spec:\n      containers:\n        - name: pause\n          image: registry.k8s.io/pause:3.9\n"
}

func TestExplorerAgainstRealK3s(t *testing.T) {
	e, chartURL := setup(t)

	t.Run("kubeconfig", func(t *testing.T) {
		rec := e.do("GET", "/kubeconfig", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "clusters:")
	})

	t.Run("browse", func(t *testing.T) {
		assert.Contains(t, names(e.list("/k8s/namespaces")), "kube-system")
		assert.NotEmpty(t, e.list("/k8s/pods?namespace=kube-system"))
		assert.NotEmpty(t, e.list("/k8s/workloads?namespace=kube-system"))
		assert.NotEmpty(t, e.list("/k8s/services"))
	})

	t.Run("logs", func(t *testing.T) {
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
	})

	t.Run("apply, restart a pod", func(t *testing.T) {
		rec := e.apply(demoNamespace + "---\n" + deployment("2"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		running := func() []map[string]interface{} {
			var out []map[string]interface{}
			for _, p := range e.list("/k8s/pods?namespace=e2e") {
				if p["status"] == "Running" && p["ready"] == "1/1" {
					out = append(out, p)
				}
			}
			return out
		}
		e.eventually("two running pods", 3*time.Minute, func() bool { return len(running()) == 2 })

		victim := running()[0]["name"].(string)
		require.Equal(t, http.StatusNoContent, e.do("DELETE", "/k8s/pods/e2e/"+victim, nil).Code)
		e.eventually("a replacement pod", 3*time.Minute, func() bool {
			rs := running()
			if len(rs) != 2 {
				return false
			}
			for _, p := range rs {
				if p["name"] == victim {
					return false
				}
			}
			return true
		})
	})

	t.Run("bad manifests", func(t *testing.T) {
		rec := e.apply("apiVersion: nope.example.com/v1\nkind: Widget\nmetadata:\n  name: w\n")
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "no resource type")

		cm := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: before\n  namespace: e2e\n"
		rec = e.apply(cm + "---\n" + deployment(`"two"`))
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "configmap/before", "the error names what was already applied")
	})

	t.Run("helm", func(t *testing.T) {
		install := func(name, chart string) *httptest.ResponseRecorder {
			return e.do("POST", "/helm/releases", map[string]interface{}{"name": name, "chart": chart, "namespace": "e2e-helm", "create_namespace": true})
		}
		release := func(name string) map[string]interface{} {
			for _, r := range e.list("/helm/releases") {
				if r["name"] == name {
					return r
				}
			}
			return nil
		}

		// K3s's own charts are neither listed nor removable
		assert.NotContains(t, names(e.list("/helm/releases")), "traefik")
		assert.Equal(t, http.StatusBadRequest, e.do("DELETE", "/helm/releases/traefik", nil).Code)

		// A chart that cannot be fetched is reported as failed, with a reason
		require.Equal(t, http.StatusAccepted, install("broken", "http://127.0.0.1:9/missing-0.1.0.tgz").Code)
		e.eventually("broken chart reported failed", 4*time.Minute, func() bool {
			r := release("broken")
			return r != nil && r["status"] == "failed"
		})
		assert.NotEmpty(t, release("broken")["message"])
		require.Equal(t, http.StatusNoContent, e.do("DELETE", "/helm/releases/broken", nil).Code)

		// A good chart installs, runs, and goes away again
		require.Equal(t, http.StatusAccepted, install("demo", chartURL).Code)
		e.eventually("demo chart deployed", 5*time.Minute, func() bool {
			r := release("demo")
			return r != nil && r["status"] == "deployed"
		})
		assert.Contains(t, names(e.list("/k8s/workloads?namespace=e2e-helm")), "demo-chart")
		require.Equal(t, http.StatusNoContent, e.do("DELETE", "/helm/releases/demo", nil).Code)
		e.eventually("demo chart removed", time.Minute, func() bool { return release("demo") == nil })
	})
}
