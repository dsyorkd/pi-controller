//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const webQuery = "?group=apps&version=v1&resource=deployments&namespace=e2e&name=web"

func (e *env) body(path string) string {
	rec := e.do("GET", path, nil)
	require.Equal(e.t, http.StatusOK, rec.Code, path+": "+rec.Body.String())
	return rec.Body.String()
}

// Generic objects: discovery, list, YAML, scale, restart, cordon, events, delete.
func (e *env) objects(t *testing.T) {
	require.Equal(t, http.StatusOK, e.apply(demoNamespace+"---\n"+deployment("1")).Code)

	types := e.body("/k8s/types")
	assert.Contains(t, types, `"resource":"deployments"`)
	assert.Contains(t, types, `"resource":"nodes"`)
	assert.Contains(t, types, `"resource":"helmcharts"`, "CRDs show up too")

	assert.Contains(t, e.body("/k8s/objects?group=apps&version=v1&resource=deployments&namespace=e2e"), `"web"`)
	assert.Contains(t, e.body("/k8s/object"+webQuery), "name: web")
	assert.NotContains(t, e.body("/k8s/object"+webQuery), "managedFields")

	require.Equal(t, http.StatusNoContent, e.do("POST", "/k8s/object/scale"+webQuery, map[string]int{"replicas": 2}).Code)
	e.eventually("two running pods after scaling", 3*time.Minute, func() bool { return len(e.runningPods()) == 2 })

	require.Equal(t, http.StatusNoContent, e.do("POST", "/k8s/object/restart"+webQuery, map[string]string{}).Code)
	assert.Contains(t, e.body("/k8s/object"+webQuery), "kubectl.kubernetes.io/restartedAt")

	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/k8s/object/scale?group=&version=v1&resource=pods&namespace=e2e&name=x", map[string]int{"replicas": 1}).Code, "pods cannot be scaled")

	e.cordon(t)

	assert.Equal(t, http.StatusOK, e.do("GET", "/k8s/events?namespace=e2e", nil).Code)

	require.Equal(t, http.StatusNoContent, e.do("DELETE", "/k8s/object"+webQuery, nil).Code)
	e.eventually("the deployment is gone", 2*time.Minute, func() bool {
		return !strings.Contains(e.body("/k8s/objects?group=apps&version=v1&resource=deployments&namespace=e2e"), `"web"`)
	})
}

func (e *env) cordon(t *testing.T) {
	nodes := e.body("/k8s/objects?group=&version=v1&resource=nodes")
	require.Contains(t, nodes, `"name"`)
	node := names(e.list("/k8s/objects?group=&version=v1&resource=nodes"))[0]
	path := "/k8s/nodes/" + node + "/schedulable"
	require.Equal(t, http.StatusNoContent, e.do("POST", path, map[string]bool{"schedulable": false}).Code)
	assert.Contains(t, e.body("/k8s/object?group=&version=v1&resource=nodes&name="+node), "unschedulable: true")
	require.Equal(t, http.StatusNoContent, e.do("POST", path, map[string]bool{"schedulable": true}).Code)
	assert.NotContains(t, e.body("/k8s/object?group=&version=v1&resource=nodes&name="+node), "unschedulable: true")
}

// Viewing a Secret never shows its values, and saving that view back never overwrites them.
func (e *env) secretsStayIntact(t *testing.T) {
	const realValue = "s3cr3t-value"
	secret := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\n  namespace: e2e\nstringData:\n  password: " + realValue + "\n"
	require.Equal(t, http.StatusOK, e.apply(secret).Code)

	q := "?group=&version=v1&resource=secrets&namespace=e2e&name=db"
	view := e.body("/k8s/object" + q)
	assert.NotContains(t, view, realValue)
	assert.NotContains(t, view, "czNjcjN0", "nor its base64 form")
	assert.Contains(t, view, "password: <hidden>")

	rec := e.apply(view)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hidden placeholder")

	raw, err := os.ReadFile(os.Getenv("E2E_KUBECONFIG"))
	require.NoError(t, err)
	cfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	require.NoError(t, err)
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	got, err := cs.CoreV1().Secrets("e2e").Get(context.Background(), "db", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, realValue, string(got.Data["password"]), "the stored value is untouched")
}

// A Secret created with `kubectl apply` carries a full copy of itself in an annotation; the viewer must not show it.
func (e *env) lastAppliedCopyIsNotShown(t *testing.T) {
	const value = "an0ther-s3cret"
	copyOfSelf := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"kc"},"stringData":{"token":"` + value + `"}}`
	secret := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: kc\n  namespace: e2e\n  annotations:\n    kubectl.kubernetes.io/last-applied-configuration: '" + copyOfSelf + "'\n    keep: me\nstringData:\n  token: " + value + "\n"
	require.Equal(t, http.StatusOK, e.apply(secret).Code)

	view := e.body("/k8s/object?group=&version=v1&resource=secrets&namespace=e2e&name=kc")
	assert.NotContains(t, view, value)
	assert.NotContains(t, view, "last-applied-configuration")
	assert.Contains(t, view, "keep: me")
	// Nothing else that lists objects carries the value either.
	assert.NotContains(t, e.body("/k8s/objects?group=&version=v1&resource=secrets&namespace=e2e"), value)
	assert.NotContains(t, e.body("/k8s/events"), value)
	rec := e.apply(secret)
	assert.NotContains(t, rec.Body.String(), value, "the apply response")
}

// The generic delete keeps the project-namespace rule and never removes system namespaces or CRDs.
func (e *env) genericDeleteGuards(t *testing.T) {
	del := func(q string) int { return e.do("DELETE", "/k8s/object"+q, nil).Code }
	require.Equal(t, http.StatusOK, e.apply("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: team-a\n").Code)

	assert.Equal(t, http.StatusBadRequest, del("?group=&version=v1&resource=namespaces&name=kube-system"))
	assert.Equal(t, http.StatusBadRequest, del("?group=&version=v1&resource=namespaces&name=default"))
	assert.Equal(t, http.StatusBadRequest, del("?group=&version=v1&resource=namespaces&name=team-a"), "not made by a project")
	assert.Equal(t, http.StatusBadRequest, del("?group=apiextensions.k8s.io&version=v1&resource=customresourcedefinitions&name=helmcharts.helm.cattle.io"))
	assert.Contains(t, names(e.list("/k8s/namespaces")), "kube-system")
	assert.Contains(t, names(e.list("/k8s/namespaces")), "team-a")
	assert.Contains(t, e.body("/k8s/types"), `"resource":"helmcharts"`)

	proj := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: pi-generic\n  labels:\n    pi-controller.io/project: demo\n"
	require.Equal(t, http.StatusOK, e.apply(proj).Code)
	assert.Equal(t, http.StatusNoContent, del("?group=&version=v1&resource=namespaces&name=pi-generic"), "a project's own namespace can go")
}

// A rejected Secret is reported by name and field only: the cluster's own text can quote the value.
func (e *env) rejectedSecretsDoNotQuoteValues(t *testing.T) {
	const marker = "48151623"
	for name, body := range map[string]string{
		"bad base64": "data:\n  token: \"!!!" + marker + "\"\n",
		"wrong type": "stringData:\n  token: " + marker + "\n",
	} {
		secret := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: bad\n  namespace: e2e\n" + body
		rec := e.apply(secret)
		assert.GreaterOrEqual(t, rec.Code, 400, name+": "+rec.Body.String())
		assert.Less(t, rec.Code, 500, name)
		assert.NotContains(t, rec.Body.String(), marker, name)
		assert.Contains(t, rec.Body.String(), `Secret \"bad\"`, name)
	}
}

// Usage from a real metrics-server, then the same endpoints after it is turned off.
func (e *env) usageFromMetricsServer(t *testing.T) {
	type usage struct {
		Data struct {
			Available bool `json:"available"`
			Items     []struct {
				Name          string `json:"name"`
				CPUMillicores int64  `json:"cpu_millicores"`
				MemoryBytes   int64  `json:"memory_bytes"`
			} `json:"items"`
		} `json:"data"`
	}
	read := func(path string) usage {
		var u usage
		rec := e.do("GET", path, nil)
		require.Equal(t, http.StatusOK, rec.Code, path+": "+rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &u))
		return u
	}
	// metrics-server needs a scrape or two before it has numbers.
	e.eventually("node usage from metrics-server", 4*time.Minute, func() bool {
		u := read("/k8s/metrics/nodes")
		return u.Data.Available && len(u.Data.Items) > 0 && u.Data.Items[0].MemoryBytes > 0
	})
	nodes := read("/k8s/metrics/nodes")
	assert.Positive(t, nodes.Data.Items[0].CPUMillicores+nodes.Data.Items[0].MemoryBytes)

	e.eventually("pod usage from metrics-server", 3*time.Minute, func() bool {
		for _, p := range read("/k8s/metrics/pods?namespace=kube-system").Data.Items {
			if strings.HasPrefix(p.Name, "coredns") && p.MemoryBytes > 0 {
				return true
			}
		}
		return false
	})

	// Turn metrics-server off: the endpoints must answer "not available", not an error.
	const ms = "?group=apps&version=v1&resource=deployments&namespace=kube-system&name=metrics-server"
	require.Equal(t, http.StatusNoContent, e.do("POST", "/k8s/object/scale"+ms, map[string]int{"replicas": 0}).Code)
	e.eventually("usage reported as not available", 3*time.Minute, func() bool {
		u := read("/k8s/metrics/nodes")
		return !u.Data.Available && len(u.Data.Items) == 0
	})
	require.Equal(t, http.StatusNoContent, e.do("POST", "/k8s/object/scale"+ms, map[string]int{"replicas": 1}).Code)
}

// Detail pages for a node, a workload and a pod, read from the cluster's own system pods.
func (e *env) describe(t *testing.T) {
	var node struct {
		Data struct {
			Ready        bool  `json:"ready"`
			CPUCapacity  int64 `json:"cpu_capacity_millicores"`
			MemCapacity  int64 `json:"memory_capacity_bytes"`
			CPURequested int64 `json:"cpu_requested_millicores"`
			PodCount     int   `json:"pod_count"`
			Arch         string
		} `json:"data"`
	}
	nodeName := names(e.list("/k8s/objects?group=&version=v1&resource=nodes"))[0]
	require.NoError(t, json.Unmarshal([]byte(e.body("/k8s/describe/nodes/"+nodeName)), &node))
	assert.True(t, node.Data.Ready)
	assert.Positive(t, node.Data.CPUCapacity)
	assert.Positive(t, node.Data.MemCapacity)
	assert.Positive(t, node.Data.PodCount, "K3s runs system pods on every node")

	var wl struct {
		Data struct {
			Rollout string `json:"rollout"`
			Pods    []struct {
				Name string `json:"name"`
			} `json:"pods"`
		} `json:"data"`
	}
	e.eventually("coredns rollout complete", 3*time.Minute, func() bool {
		wl.Data.Pods = nil
		if err := json.Unmarshal([]byte(e.body("/k8s/describe/workloads/Deployment/kube-system/coredns")), &wl); err != nil {
			return false
		}
		return wl.Data.Rollout == "complete" && len(wl.Data.Pods) > 0
	})

	var pod struct {
		Data struct {
			Containers []struct {
				Name  string `json:"name"`
				Image string `json:"image"`
				State string `json:"state"`
			} `json:"container_details"`
			Owner string `json:"owner"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.body("/k8s/describe/pods/kube-system/"+wl.Data.Pods[0].Name)), &pod))
	require.NotEmpty(t, pod.Data.Containers)
	assert.NotEmpty(t, pod.Data.Containers[0].Image)
	assert.Equal(t, "running", pod.Data.Containers[0].State)
	assert.Contains(t, pod.Data.Owner, "ReplicaSet/")

	assert.Equal(t, http.StatusNotFound, e.do("GET", "/k8s/describe/pods/kube-system/no-such-pod", nil).Code)
}
