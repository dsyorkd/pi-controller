package k8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// metricsClient serves the given metrics objects; the fake needs them created under their real resource names.
func metricsClient(objs ...*unstructured.Unstructured) (*Client, *dynamicfake.FakeDynamicClient) {
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		nodeMetricsGVR: "NodeMetricsList", podMetricsGVR: "PodMetricsList",
	})
	for _, o := range objs {
		gvr := nodeMetricsGVR
		if o.GetKind() == "PodMetrics" {
			gvr = podMetricsGVR
		}
		var err error
		if o.GetNamespace() != "" {
			_, err = dc.Resource(gvr).Namespace(o.GetNamespace()).Create(context.Background(), o, metav1.CreateOptions{})
		} else {
			_, err = dc.Resource(gvr).Create(context.Background(), o, metav1.CreateOptions{})
		}
		if err != nil {
			panic(err)
		}
	}
	return exploreClient().withDynamic(dc, nil), dc
}

func TestMetrics_NodesAndPods(t *testing.T) {
	node := obj("metrics.k8s.io/v1beta1", "NodeMetrics", "", "n1", map[string]interface{}{"usage": map[string]interface{}{"cpu": "250m", "memory": "512Mi"}})
	pod := obj("metrics.k8s.io/v1beta1", "PodMetrics", "d", "web-1", map[string]interface{}{"containers": []interface{}{
		map[string]interface{}{"name": "a", "usage": map[string]interface{}{"cpu": "100m", "memory": "64Mi"}},
		map[string]interface{}{"name": "b", "usage": map[string]interface{}{"cpu": "1500000n", "memory": "bogus"}},
	}})
	c, _ := metricsClient(node, pod)

	n, err := c.NodeMetrics(context.Background())
	require.NoError(t, err)
	assert.True(t, n.Available)
	require.Len(t, n.Items, 1)
	assert.Equal(t, int64(250), n.Items[0].CPUMillicores)
	assert.Equal(t, int64(512<<20), n.Items[0].MemoryBytes)

	p, err := c.PodMetrics(context.Background(), "d")
	require.NoError(t, err)
	require.Len(t, p.Items, 1)
	assert.Equal(t, int64(102), p.Items[0].CPUMillicores, "containers are added up; 1500000n rounds up to 2m; a bad value counts as zero")
	assert.Equal(t, int64(64<<20), p.Items[0].MemoryBytes)

	other, err := c.PodMetrics(context.Background(), "elsewhere")
	require.NoError(t, err)
	assert.True(t, other.Available)
	assert.Empty(t, other.Items)
}

func TestMetrics_NoMetricsServerIsNotAnError(t *testing.T) {
	for name, e := range map[string]error{
		"not found":   apierrors.NewNotFound(schema.GroupResource{Group: "metrics.k8s.io", Resource: "nodes"}, ""),
		"unavailable": apierrors.NewServiceUnavailable("the server is currently unable to handle the request"),
	} {
		c, dc := metricsClient()
		dc.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, e })
		u, err := c.NodeMetrics(context.Background())
		require.NoError(t, err, name)
		assert.False(t, u.Available, name)
		assert.Empty(t, u.Items, name)
	}
	c, dc := metricsClient()
	dc.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", nil)
	})
	_, err := c.NodeMetrics(context.Background())
	assert.Error(t, err, "other failures are real errors")
}
