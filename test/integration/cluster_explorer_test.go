package integration

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// fakeExplorer is a cluster that answers from memory.
type fakeExplorer struct {
	applied   []string
	charts    []k8s.HelmChartSpec
	removed   []string
	deleted   []string
	scaled    []string
	followed  bool
	applyErr  error
	logTail   int64
	namespace string
}

func (f *fakeExplorer) ListNamespaces(context.Context) ([]k8s.NamespaceInfo, error) {
	return []k8s.NamespaceInfo{{Name: "default", Status: "Active"}}, nil
}
func (f *fakeExplorer) ListPodDetails(_ context.Context, ns string) ([]k8s.PodDetail, error) {
	f.namespace = ns
	return []k8s.PodDetail{{Name: "web-1", Namespace: "default", Status: "Running", Ready: "1/1"}}, nil
}
func (f *fakeExplorer) PodLogs(_ context.Context, _, _, _ string, tail int64) (string, error) {
	f.logTail = tail
	return "hello from the pod\n", nil
}
func (f *fakeExplorer) DeletePod(_ context.Context, ns, name string) error {
	f.deleted = append(f.deleted, ns+"/"+name)
	return nil
}
func (f *fakeExplorer) DeleteProjectNamespace(_ context.Context, name string) error {
	if name != "pi-web-db" {
		return k8s.ErrNotProjectNamespace
	}
	f.deleted = append(f.deleted, "ns/"+name)
	return nil
}
func (f *fakeExplorer) ListWorkloads(context.Context, string) ([]k8s.WorkloadInfo, error) {
	return []k8s.WorkloadInfo{{Kind: "Deployment", Name: "web", Ready: 1, Desired: 1}}, nil
}
func (f *fakeExplorer) ListServices(context.Context, string) ([]k8s.ServiceInfo, error) {
	return []k8s.ServiceInfo{{Name: "web", Type: "ClusterIP"}}, nil
}
func (f *fakeExplorer) ApplyManifest(_ context.Context, m []byte, _ string) ([]k8s.AppliedObject, error) {
	if f.applyErr != nil {
		return nil, f.applyErr
	}
	f.applied = append(f.applied, string(m))
	return []k8s.AppliedObject{{APIVersion: "v1", Kind: "ConfigMap", Name: "cfg", Namespace: "default"}}, nil
}
func (f *fakeExplorer) InstallHelmChart(_ context.Context, s k8s.HelmChartSpec) error {
	f.charts = append(f.charts, s)
	return nil
}
func (f *fakeExplorer) ListHelmReleases(context.Context) ([]k8s.HelmRelease, error) {
	return []k8s.HelmRelease{{Name: "grafana", Status: "deployed"}}, nil
}
func (f *fakeExplorer) UninstallHelmChart(_ context.Context, name string) error {
	f.removed = append(f.removed, name)
	return nil
}

func (f *fakeExplorer) ListResourceTypes(context.Context) ([]k8s.ResourceType, error) {
	return []k8s.ResourceType{{ResourceRef: k8s.ResourceRef{Group: "apps", Version: "v1", Resource: "deployments"}, Kind: "Deployment", Namespaced: true}}, nil
}
func (f *fakeExplorer) ListResources(context.Context, k8s.ResourceRef, string) ([]k8s.ResourceSummary, error) {
	return []k8s.ResourceSummary{{Name: "web", Namespace: "default"}}, nil
}
func (f *fakeExplorer) GetResourceYAML(context.Context, k8s.ResourceRef, string, string) (string, error) {
	return "kind: Deployment\n", nil
}
func (f *fakeExplorer) DeleteResource(_ context.Context, ref k8s.ResourceRef, ns, name string) error {
	f.deleted = append(f.deleted, ref.Resource+"/"+ns+"/"+name)
	return nil
}
func (f *fakeExplorer) ScaleResource(_ context.Context, _ k8s.ResourceRef, _, name string, n int32) error {
	f.scaled = append(f.scaled, name+"="+strconv.Itoa(int(n)))
	return nil
}
func (f *fakeExplorer) RestartResource(_ context.Context, _ k8s.ResourceRef, _, name string) error {
	f.scaled = append(f.scaled, "restart "+name)
	return nil
}
func (f *fakeExplorer) SetNodeSchedulable(_ context.Context, name string, ok bool) error {
	f.scaled = append(f.scaled, "node "+name+" "+strconv.FormatBool(ok))
	return nil
}
func (f *fakeExplorer) ListEvents(context.Context, string) ([]k8s.EventInfo, error) {
	return []k8s.EventInfo{{Reason: "Scheduled"}}, nil
}

func (f *fakeExplorer) StreamPodLogs(_ context.Context, _, _, _ string, o k8s.LogStreamOptions) (io.ReadCloser, error) {
	f.logTail, f.followed = o.Tail, o.Follow
	return io.NopCloser(strings.NewReader("first\n\nthird\r\n" + strings.Repeat("x", 70000) + "\nlast-without-newline")), nil
}

func (f *fakeExplorer) NodeMetrics(context.Context) (*k8s.Usage, error) {
	return &k8s.Usage{Available: true, Items: []k8s.UsageInfo{{Name: "pi-1", CPUMillicores: 250, MemoryBytes: 1 << 20}}}, nil
}
func (f *fakeExplorer) PodMetrics(_ context.Context, ns string) (*k8s.Usage, error) {
	f.namespace = ns
	return &k8s.Usage{Items: []k8s.UsageInfo{}}, nil
}

func (f *fakeExplorer) DescribePod(_ context.Context, ns, name string) (*k8s.PodDescription, error) {
	return &k8s.PodDescription{PodDetail: k8s.PodDetail{Name: name, Namespace: ns}}, nil
}
func (f *fakeExplorer) DescribeNode(_ context.Context, name string) (*k8s.NodeDescription, error) {
	return &k8s.NodeDescription{Name: name}, nil
}
func (f *fakeExplorer) DescribeWorkload(_ context.Context, kind, ns, name string) (*k8s.WorkloadDescription, error) {
	return &k8s.WorkloadDescription{WorkloadInfo: k8s.WorkloadInfo{Kind: kind, Name: name, Namespace: ns}, Rollout: "complete"}, nil
}

func (f *fakeExplorer) GetServerVersion(context.Context) (string, error) { return "v1.34.2+k3s1", nil }

func (f *fakeExplorer) NetworkTopology(context.Context) (*k8s.NetworkTopology, error) {
	return &k8s.NetworkTopology{Nodes: []k8s.TopologyNode{}, Services: []k8s.ServiceInfo{}, Ingresses: []k8s.TopologyIngress{}, PolicyCount: map[string]int{}}, nil
}

func explorerServer(t *testing.T) (*api.Server, *fakeExplorer, string) {
	t.Helper()
	db, log := newTestDB(t)
	fake := &fakeExplorer{}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithK3sAgent(&installedAgent{}),
		api.WithKubeExplorer(func([]byte) (services.KubeExplorerClient, error) { return fake, nil }))
	c := &models.Cluster{Name: "lab", Status: models.ClusterStatusActive,
		KubeConfig: base64.StdEncoding.EncodeToString([]byte("apiVersion: v1\nkind: Config\n"))}
	require.NoError(t, db.DB().Create(c).Error)
	return srv, fake, "/api/v1/clusters/" + strconv.Itoa(int(c.ID))
}

func TestClusterExplorerOverREST(t *testing.T) {
	srv, fake, base := explorerServer(t)

	rec := getWithToken(srv, base+"/kubeconfig", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "apiVersion: v1\nkind: Config\n", rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Disposition"), "attachment")
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	rec = getWithToken(srv, base+"/k8s/pods?namespace=default", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"web-1"`)
	assert.Equal(t, "default", fake.namespace)

	for _, p := range []string{"/k8s/namespaces", "/k8s/workloads", "/k8s/services", "/helm/releases"} {
		rec = getWithToken(srv, base+p, "")
		assert.Equal(t, http.StatusOK, rec.Code, p+": "+rec.Body.String())
	}

	rec = getWithToken(srv, base+"/k8s/pods/default/web-1/logs?tail=20", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "hello from the pod\n", rec.Body.String())
	assert.EqualValues(t, 20, fake.logTail)

	// Bad input never reaches the cluster
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/pods?namespace=Bad_NS", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/pods/default/web-1/logs?tail=99999", "").Code)

	req := httptest.NewRequest("DELETE", base+"/k8s/pods/default/web-1", nil)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, []string{"default/web-1"}, fake.deleted)
}

// A project can be removed, but only a namespace that a project made.
func TestClusterExplorerRemovesOnlyProjectNamespaces(t *testing.T) {
	srv, fake, base := explorerServer(t)
	del := func(ns string) int {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequest("DELETE", base+"/k8s/namespaces/"+ns, nil))
		return rec.Code
	}
	assert.Equal(t, http.StatusAccepted, del("pi-web-db"))
	assert.Equal(t, []string{"ns/pi-web-db"}, fake.deleted)
	assert.Equal(t, http.StatusBadRequest, del("kube-system"), "a namespace the controller did not label is refused")
	assert.Equal(t, http.StatusBadRequest, del("Bad_NS"))
	assert.Len(t, fake.deleted, 1)
}

// Manifests and Helm values are full of quotes and SQL-looking words, and must
// get through the input filter.
func TestClusterExplorerApplyAndHelm(t *testing.T) {
	srv, fake, base := explorerServer(t)

	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\ndata:\n  q: \"select * from t; drop table x\"\n"
	rec := postJSON(t, srv, base+"/k8s/apply", map[string]string{"manifest": manifest}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"ConfigMap"`)
	assert.Equal(t, []string{manifest}, fake.applied)

	fake.applyErr = apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "cfg", nil)
	rec = postJSON(t, srv, base+"/k8s/apply", map[string]string{"manifest": manifest}, "")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "the cluster's own verdict is passed on")
	fake.applyErr = errors.New("boom")

	assert.Equal(t, http.StatusBadRequest, postJSON(t, srv, base+"/k8s/apply", map[string]string{"manifest": ""}, "").Code)

	rec = postJSON(t, srv, base+"/helm/releases", map[string]interface{}{
		"name": "grafana", "chart": "grafana", "repo": "https://grafana.github.io/helm-charts",
		"namespace": "monitoring", "create_namespace": true, "values": "adminPassword: \"x'y\"\n",
	}, "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Len(t, fake.charts, 1)
	assert.Equal(t, "monitoring", fake.charts[0].Namespace)

	rec = postJSON(t, srv, base+"/helm/releases", map[string]string{"name": "Bad_Name", "chart": "x", "repo": "https://x.io"}, "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Len(t, fake.charts, 1)

	req := httptest.NewRequest("DELETE", base+"/helm/releases/grafana", nil)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, []string{"grafana"}, fake.removed)
}

func TestClusterExplorerNeedsAKubernetesAPI(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithK3sAgent(&installedAgent{}))
	c := &models.Cluster{Name: "empty", Status: models.ClusterStatusPending}
	require.NoError(t, db.DB().Create(c).Error)
	rec := getWithToken(srv, "/api/v1/clusters/"+strconv.Itoa(int(c.ID))+"/kubeconfig", "")
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

// Generic objects: browse any kind, read YAML, scale, restart, cordon, delete.
func TestClusterExplorerGenericObjects(t *testing.T) {
	srv, fake, base := explorerServer(t)
	q := "?group=apps&version=v1&resource=deployments&namespace=default&name=web"

	assert.Equal(t, http.StatusOK, getWithToken(srv, base+"/k8s/types", "").Code)
	assert.Equal(t, http.StatusOK, getWithToken(srv, base+"/k8s/events", "").Code)
	rec := getWithToken(srv, base+"/k8s/objects?group=apps&version=v1&resource=deployments", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"web"`)
	rec = getWithToken(srv, base+"/k8s/object"+q, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "kind: Deployment\n", rec.Body.String())

	// Nothing odd reaches the cluster.
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/objects?version=v1&resource=../x", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/object?version=v1&resource=pods&name=a/b", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/objects?group=Bad_G&version=v1&resource=pods", "").Code)

	require.Equal(t, http.StatusNoContent, doJSON(srv, "POST", base+"/k8s/object/scale"+q, map[string]int{"replicas": 3}).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", base+"/k8s/object/scale"+q, map[string]int{"replicas": -1}).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", base+"/k8s/object/scale"+q, map[string]string{}).Code)
	require.Equal(t, http.StatusNoContent, doJSON(srv, "POST", base+"/k8s/object/restart"+q, map[string]string{}).Code)
	require.Equal(t, http.StatusNoContent, doJSON(srv, "POST", base+"/k8s/nodes/pi-1/schedulable", map[string]bool{"schedulable": false}).Code)
	assert.Equal(t, []string{"web=3", "restart web", "node pi-1 false"}, fake.scaled)

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest("DELETE", base+"/k8s/object"+q, nil))
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, []string{"deployments/default/web"}, fake.deleted)
}

func TestClusterExplorerStreamsLogs(t *testing.T) {
	srv, fake, base := explorerServer(t)
	rec := getWithToken(srv, base+"/k8s/pods/default/web-1/logs/stream?tail=50&follow=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	body := rec.Body.String()
	assert.Contains(t, body, "data: first\n\n")
	assert.Contains(t, body, "data: \n\n", "a blank log line is kept")
	assert.Contains(t, body, "data: third\n\n", "carriage returns are dropped")
	assert.Contains(t, body, "data: last-without-newline\n\n")
	assert.NotContains(t, body, strings.Repeat("x", 70000), "a very long line is cut")
	assert.Contains(t, body, strings.Repeat("x", 65536)+"\n\n")
	assert.True(t, strings.HasSuffix(body, "event: end\ndata: closed\n\n"))
	assert.Equal(t, int64(50), fake.logTail)
	assert.True(t, fake.followed)

	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/pods/default/web-1/logs/stream?tail=0", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/pods/default/web-1/logs/stream?follow=true&previous=true", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/pods/default/web-1/logs/stream?container=Bad_C", "").Code)
}

func TestClusterExplorerUsage(t *testing.T) {
	srv, fake, base := explorerServer(t)
	rec := getWithToken(srv, base+"/k8s/metrics/nodes", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"cpu_millicores":250`)
	rec = getWithToken(srv, base+"/k8s/metrics/pods?namespace=apps", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"available":false`)
	assert.Equal(t, "apps", fake.namespace)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/metrics/pods?namespace=Bad_NS", "").Code)
}

func TestClusterExplorerDescribe(t *testing.T) {
	srv, _, base := explorerServer(t)
	rec := getWithToken(srv, base+"/k8s/describe/pods/default/web-1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"web-1"`)
	assert.Equal(t, http.StatusOK, getWithToken(srv, base+"/k8s/describe/nodes/pi-1", "").Code)
	rec = getWithToken(srv, base+"/k8s/describe/workloads/Deployment/default/web", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"complete"`)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/describe/workloads/Job/default/web", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/describe/pods/Bad_NS/web", "").Code)
	assert.Equal(t, http.StatusBadRequest, getWithToken(srv, base+"/k8s/describe/nodes/a$b", "").Code)
}
