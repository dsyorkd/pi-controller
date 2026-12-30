package k8s

import (
	"context"
	"io"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func resClient(objs ...runtime.Object) (*Client, *dynamicfake.FakeDynamicClient) {
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "secrets"}:                                                  "SecretList",
		{Version: "v1", Resource: "namespaces"}:                                               "NamespaceList",
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}: "CustomResourceDefinitionList",
		{Version: "v1", Resource: "nodes"}:                                                    "NodeList",
		{Version: "v1", Resource: "events"}:                                                   "EventList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                               "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "replicasets"}:                               "ReplicaSetList",
		{Group: "apps", Version: "v1", Resource: "daemonsets"}:                                "DaemonSetList",
		{Group: "apps", Version: "v1", Resource: "statefulsets"}:                              "StatefulSetList",
	}, objs...)
	return exploreClient().withDynamic(dc, nil), dc
}

func obj(apiVersion, kind, ns, name string, extra map[string]interface{}) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]interface{}{"name": name}}}
	if ns != "" {
		o.SetNamespace(ns)
	}
	for k, v := range extra {
		o.Object[k] = v
	}
	return o
}

var deployRef = ResourceRef{Group: "apps", Version: "v1", Resource: "deployments"}

func TestGetResourceYAML_HidesSecretValuesAndManagedFields(t *testing.T) {
	s := obj("v1", "Secret", "default", "db", map[string]interface{}{"data": map[string]interface{}{"password": "c2VjcmV0"}})
	s.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "x"}})
	c, _ := resClient(s)
	out, err := c.GetResourceYAML(context.Background(), ResourceRef{Version: "v1", Resource: "secrets"}, "default", "db")
	require.NoError(t, err)
	assert.Contains(t, out, "password: <hidden>")
	assert.NotContains(t, out, "c2VjcmV0")
	assert.NotContains(t, out, "managedFields")
}

func TestListAndDeleteResources(t *testing.T) {
	c, _ := resClient(obj("apps/v1", "Deployment", "a", "web", nil), obj("apps/v1", "Deployment", "b", "api", nil))
	all, err := c.ListResources(context.Background(), deployRef, "")
	require.NoError(t, err)
	assert.Len(t, all, 2)
	one, err := c.ListResources(context.Background(), deployRef, "a")
	require.NoError(t, err)
	require.Len(t, one, 1)
	assert.Equal(t, "web", one[0].Name)

	require.NoError(t, c.DeleteResource(context.Background(), deployRef, "a", "web"))
	left, _ := c.ListResources(context.Background(), deployRef, "")
	assert.Len(t, left, 1)
	_, err = c.ListResources(context.Background(), ResourceRef{}, "")
	assert.Error(t, err)
}

func TestScaleRestartAndCordon(t *testing.T) {
	c, dc := resClient(obj("apps/v1", "Deployment", "a", "web", nil), obj("v1", "Node", "", "n1", nil))
	var patches []string
	dc.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		assert.Equal(t, types.MergePatchType, pa.GetPatchType())
		patches = append(patches, string(pa.GetPatch()))
		return true, &unstructured.Unstructured{Object: map[string]interface{}{}}, nil
	})
	ctx := context.Background()
	require.NoError(t, c.ScaleResource(ctx, deployRef, "a", "web", 3))
	require.NoError(t, c.RestartResource(ctx, deployRef, "a", "web"))
	require.NoError(t, c.SetNodeSchedulable(ctx, "n1", false))
	require.Len(t, patches, 3)
	assert.Equal(t, `{"spec":{"replicas":3}}`, patches[0])
	assert.Contains(t, patches[1], restartAnnotation)
	assert.Equal(t, `{"spec":{"unschedulable":true}}`, patches[2])

	assert.Error(t, c.ScaleResource(ctx, deployRef, "a", "web", -1))
	assert.Error(t, c.ScaleResource(ctx, ResourceRef{Version: "v1", Resource: "pods"}, "a", "p", 1))
	assert.Error(t, c.RestartResource(ctx, ResourceRef{Group: "apps", Version: "v1", Resource: "replicasets"}, "a", "r"))
}

func TestListEvents_NewestLast(t *testing.T) {
	ev := func(name, ts, reason string) *unstructured.Unstructured {
		return obj("v1", "Event", "a", name, map[string]interface{}{"lastTimestamp": ts, "reason": reason, "type": "Warning", "count": int64(2),
			"involvedObject": map[string]interface{}{"kind": "Pod", "name": "p"}})
	}
	c, _ := resClient(ev("e2", "2026-01-02T00:00:00Z", "Later"), ev("e1", "2026-01-01T00:00:00Z", "Earlier"))
	out, err := c.ListEvents(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, out, 2)
	assert.Equal(t, "Earlier", out[0].Reason)
	assert.Equal(t, "Pod/p", out[1].Object)
	assert.Equal(t, int32(2), out[1].Count)
}

func TestApplyRefusesSecretWithHiddenPlaceholder(t *testing.T) {
	c, dc := resClient()
	patched := 0
	dc.PrependReactor("patch", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		patched++
		return true, &unstructured.Unstructured{Object: map[string]interface{}{}}, nil
	})
	for _, field := range []string{"data", "stringData"} {
		m := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: first}\n---\napiVersion: v1\nkind: Secret\nmetadata: {name: db}\n" + field + ":\n  password: <hidden>\n"
		_, err := c.ApplyManifest(context.Background(), []byte(m), "default")
		require.Error(t, err, field)
		assert.Contains(t, err.Error(), "hidden placeholder")
	}
	assert.Zero(t, patched, "nothing is applied, not even the objects before the Secret")
}

func TestGetResourceYAML_DropsLastAppliedCopy(t *testing.T) {
	s := obj("v1", "Secret", "default", "db", map[string]interface{}{"data": map[string]interface{}{"password": "c2VjcmV0"}})
	s.SetAnnotations(map[string]string{lastAppliedAnnotation: `{"data":{"password":"c2VjcmV0"}}`, "keep": "me"})
	cm := obj("v1", "ConfigMap", "default", "cfg", nil)
	cm.SetAnnotations(map[string]string{lastAppliedAnnotation: `{"x":"y"}`})
	c, _ := resClient(s, cm)
	out, err := c.GetResourceYAML(context.Background(), ResourceRef{Version: "v1", Resource: "secrets"}, "default", "db")
	require.NoError(t, err)
	assert.NotContains(t, out, "c2VjcmV0")
	assert.NotContains(t, out, "last-applied")
	assert.Contains(t, out, "keep: me")
}

func TestDeleteResource_GuardsNamespacesAndCRDs(t *testing.T) {
	proj := obj("v1", "Namespace", "", "pi-demo", nil)
	proj.SetLabels(map[string]string{ProjectLabel: "demo"})
	sys := obj("v1", "Namespace", "", "kube-system", nil)
	sys.SetLabels(map[string]string{ProjectLabel: "oops"}) // even a label does not unlock a system namespace
	other := obj("v1", "Namespace", "", "team-a", nil)
	crd := obj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "widgets.example.com", nil)
	c, _ := resClient(proj, sys, other, crd)
	ctx := context.Background()
	nsRef := ResourceRef{Version: "v1", Resource: "namespaces"}

	assert.ErrorIs(t, c.DeleteResource(ctx, nsRef, "", "kube-system"), ErrProtectedObject)
	assert.ErrorIs(t, c.DeleteResource(ctx, nsRef, "", "team-a"), ErrNotProjectNamespace)
	assert.ErrorIs(t, c.DeleteResource(ctx, ResourceRef{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}, "", "widgets.example.com"), ErrProtectedObject)
	require.NoError(t, c.DeleteResource(ctx, nsRef, "", "pi-demo"))
	left, _ := c.ListResources(ctx, nsRef, "")
	assert.Len(t, left, 2)
}

func TestApplySecretErrorsNeverQuoteTheCluster(t *testing.T) {
	c, dc := resClient()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	c.withDynamic(dc, resettable{mapper})
	leak := "hunter2-48151623"
	dc.PrependReactor("patch", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		e := apierrors.NewInvalid(schema.GroupKind{Kind: "Secret"}, "db", nil)
		e.ErrStatus.Message = "Secret \"db\" is invalid: data[token]: Invalid value: \"" + leak + "\": illegal base64 data"
		e.ErrStatus.Details.Causes = []metav1.StatusCause{{Field: "data[token]", Message: leak}}
		return true, nil, e
	})
	_, err := c.ApplyManifest(context.Background(), []byte("apiVersion: v1\nkind: Secret\nmetadata: {name: db}\ndata: {token: \""+leak+"\"}\n"), "default")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), leak)
	assert.Contains(t, err.Error(), `Secret "db"`)
	assert.Contains(t, err.Error(), "data[token]")
	_, _, isAPI := IsAPIError(err)
	assert.False(t, isAPI, "the cluster's own text is not passed on")

	// Other kinds keep the cluster's message, which is useful and holds no secrets.
	_, err = c.ApplyManifest(context.Background(), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm}\n"), "default")
	require.Error(t, err)
	_, msg, isAPI := IsAPIError(err)
	assert.True(t, isAPI)
	assert.Contains(t, msg, leak)
}

func TestStreamPodLogs_ReadsTheStream(t *testing.T) {
	c := exploreClient(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "d"}})
	s, err := c.StreamPodLogs(context.Background(), "d", "web-1", "app", LogStreamOptions{Tail: 10, Follow: true})
	require.NoError(t, err)
	defer s.Close()
	b, err := io.ReadAll(s)
	require.NoError(t, err)
	assert.Equal(t, "fake logs", string(b))
}
