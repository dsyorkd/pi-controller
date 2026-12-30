package k8s

import (
	"context"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// UsageInfo is what one node or pod uses right now, as metrics-server reports it.
type UsageInfo struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace,omitempty"`
	CPUMillicores int64  `json:"cpu_millicores"`
	MemoryBytes   int64  `json:"memory_bytes"`
}

// Usage is a metrics answer. Available is false when the cluster has no metrics-server (K3s ships one,
// but it can be disabled or still starting), which is a normal state and not an error.
type Usage struct {
	Available bool        `json:"available"`
	Items     []UsageInfo `json:"items"`
}

var (
	nodeMetricsGVR = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}
	podMetricsGVR  = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
)

// NodeMetrics returns current CPU and memory use per node.
func (c *Client) NodeMetrics(ctx context.Context) (*Usage, error) {
	return c.usage(ctx, nodeMetricsGVR, "", false)
}

// PodMetrics returns current CPU and memory use per pod (all containers added up); empty namespace means all.
func (c *Client) PodMetrics(ctx context.Context, namespace string) (*Usage, error) {
	return c.usage(ctx, podMetricsGVR, namespace, true)
}

func (c *Client) usage(ctx context.Context, gvr schema.GroupVersionResource, namespace string, perContainer bool) (*Usage, error) {
	dyn, err := c.dynamicAccess()
	if err != nil {
		return nil, err
	}
	var list *unstructured.UnstructuredList
	if namespace == "" {
		list, err = dyn.client.Resource(gvr).List(ctx, metav1.ListOptions{})
	} else {
		list, err = dyn.client.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsServiceUnavailable(err) {
			return &Usage{Items: []UsageInfo{}}, nil
		}
		return nil, err
	}
	out := &Usage{Available: true, Items: make([]UsageInfo, 0, len(list.Items))}
	for i := range list.Items {
		o := &list.Items[i]
		u := UsageInfo{Name: o.GetName(), Namespace: o.GetNamespace()}
		if perContainer {
			ctrs, _, _ := unstructured.NestedSlice(o.Object, "containers")
			for _, ctr := range ctrs {
				if m, ok := ctr.(map[string]interface{}); ok {
					cpu, mem := quantities(m["usage"])
					u.CPUMillicores += cpu
					u.MemoryBytes += mem
				}
			}
		} else {
			usage, _, _ := unstructured.NestedMap(o.Object, "usage")
			u.CPUMillicores, u.MemoryBytes = quantities(usage)
		}
		out.Items = append(out.Items, u)
	}
	sort.Slice(out.Items, func(i, j int) bool {
		if out.Items[i].Namespace != out.Items[j].Namespace {
			return out.Items[i].Namespace < out.Items[j].Namespace
		}
		return out.Items[i].Name < out.Items[j].Name
	})
	return out, nil
}

// quantities reads cpu (as millicores) and memory (as bytes) from a metrics usage map; bad values count as zero.
func quantities(v interface{}) (cpuMilli, memBytes int64) {
	m, ok := v.(map[string]interface{})
	if !ok {
		return 0, 0
	}
	if s, ok := m["cpu"].(string); ok {
		if q, err := resource.ParseQuantity(s); err == nil {
			cpuMilli = q.MilliValue()
		}
	}
	if s, ok := m["memory"].(string); ok {
		if q, err := resource.ParseQuantity(s); err == nil {
			memBytes = q.Value()
		}
	}
	return cpuMilli, memBytes
}
