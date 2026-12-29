package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func pod(ns, name, node string, owner string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: corev1.PodSpec{NodeName: node}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: owner, Name: "o"}}
	}
	return p
}

// withEviction makes evicting a pod delete it, as a real API server does.
func withEviction(cs *fake.Clientset) *[]string {
	var evicted []string
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		name := a.(k8stesting.CreateAction).GetObject().(interface{ GetName() string }).GetName()
		evicted = append(evicted, a.GetNamespace()+"/"+name)
		_ = cs.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, a.GetNamespace(), name)
		return true, nil, nil
	})
	return &evicted
}

func TestDrainNode_CordonsAndEvictsOnlyWhatShouldGo(t *testing.T) {
	drainPoll = time.Millisecond
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}},
		pod("apps", "web", "pi4", "ReplicaSet"),
		pod("apps", "elsewhere", "pi5", "ReplicaSet"),
		pod("kube-system", "svclb", "pi4", "DaemonSet"),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "static", Namespace: "kube-system", Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "x"}}, Spec: corev1.PodSpec{NodeName: "pi4"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "apps"}, Spec: corev1.PodSpec{NodeName: "pi4"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
	)
	evicted := withEviction(cs)
	c := NewClientWithClientset(cs, nil, logrus.New())

	require.NoError(t, c.DrainNode(context.Background(), "pi4"))
	assert.Equal(t, []string{"apps/web"}, *evicted)
	n, err := cs.CoreV1().Nodes().Get(context.Background(), "pi4", metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, n.Spec.Unschedulable, "cordoned")
}

func TestDrainNode_GivesUpAfterTheTimeout(t *testing.T) {
	drainPoll = time.Millisecond
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}}, pod("apps", "stuck", "pi4", "ReplicaSet"))
	// Evictions are accepted but the pod never goes away.
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return a.GetSubresource() == "eviction", nil, nil
	})
	c := NewClientWithClientset(cs, nil, logrus.New())
	c.SetDrainTimeout(20 * time.Millisecond)

	err := c.DrainNode(context.Background(), "pi4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 pods still on pi4")
}

func TestDeleteNode_RemovesNodeAndK3sPasswordAndToleratesMissing(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pi4.node-password.k3s", Namespace: "kube-system"}},
	)
	c := NewClientWithClientset(cs, nil, logrus.New())
	ctx := context.Background()

	require.NoError(t, c.DeleteNode(ctx, "pi4"))
	_, err := cs.CoreV1().Nodes().Get(ctx, "pi4", metav1.GetOptions{})
	assert.Error(t, err)
	_, err = cs.CoreV1().Secrets("kube-system").Get(ctx, "pi4.node-password.k3s", metav1.GetOptions{})
	assert.Error(t, err)
	assert.NoError(t, c.DeleteNode(ctx, "pi4"), "already gone is fine")
}

func piNodeDyn(t *testing.T) (*Client, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	crd := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
	pn := schema.GroupVersionKind{Group: PiNodeGroup, Version: PiNodeVersion, Kind: PiNodeKind}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(crd, meta.RESTScopeRoot)
	mapper.Add(pn, meta.RESTScopeRoot)
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{piNodeGVR: "PiNodeList"})
	return NewClientWithClientset(fake.NewSimpleClientset(), nil, logrus.New()).withDynamic(dc, resettable{mapper}), dc
}

func TestPiNode_CRDAndResourceAreAppliedAndDeleted(t *testing.T) {
	c, dc := piNodeDyn(t)
	var patched []map[string]interface{}
	dc.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		assert.Equal(t, types.ApplyPatchType, pa.GetPatchType())
		u := &unstructured.Unstructured{}
		require.NoError(t, u.UnmarshalJSON(pa.GetPatch()))
		patched = append(patched, u.Object)
		return true, u, nil
	})
	ctx := context.Background()

	require.NoError(t, c.EnsurePiNodeCRD(ctx))
	seen := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	until := seen.Add(15 * time.Minute)
	require.NoError(t, c.SyncPiNode(ctx, PiNodeState{Name: "pi4", Phase: PiNodePhaseUpgrading, Message: "upgrade", LastHeartbeat: &seen, MaintenanceUntil: &until, GraceSeconds: 600}))

	require.Len(t, patched, 2)
	assert.Equal(t, "CustomResourceDefinition", patched[0]["kind"])
	assert.Equal(t, "pinodes.pi-controller.io", patched[0]["metadata"].(map[string]interface{})["name"])
	cr := patched[1]
	assert.Equal(t, "pi-controller.io/v1alpha1", cr["apiVersion"])
	status := cr["status"].(map[string]interface{})
	assert.Equal(t, "Upgrading", status["phase"])
	assert.Equal(t, "2026-12-20T01:02:03Z", status["lastHeartbeat"])
	assert.Equal(t, "2026-12-20T01:17:03Z", status["maintenanceUntil"])
	assert.NotContains(t, status, "removeAfter")

	_, err := dc.Resource(piNodeGVR).Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "pi-controller.io/v1alpha1", "kind": "PiNode", "metadata": map[string]interface{}{"name": "pi4"}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.DeletePiNode(ctx, "pi4"))
	assert.NoError(t, c.DeletePiNode(ctx, "pi4"), "already gone is fine")
}

func TestDrainNode_ListErrorIsNotSuccess(t *testing.T) {
	drainPoll = time.Millisecond
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}}, pod("apps", "web", "pi4", "ReplicaSet"))
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	c := NewClientWithClientset(cs, nil, logrus.New())
	c.SetDrainTimeout(20 * time.Millisecond)

	err := c.DrainNode(context.Background(), "pi4")
	require.Error(t, err, "pods that could not be listed are not 'drained'")
	assert.Contains(t, err.Error(), "apiserver down")
}

func TestDrainNode_RetriesAfterATransientListError(t *testing.T) {
	drainPoll = time.Millisecond
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}}, pod("apps", "web", "pi4", "ReplicaSet"))
	fails := 2
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fails > 0 {
			fails--
			return true, nil, errors.New("blip")
		}
		return false, nil, nil
	})
	evicted := withEviction(cs)
	c := NewClientWithClientset(cs, nil, logrus.New())
	c.SetDrainTimeout(time.Second)

	require.NoError(t, c.DrainNode(context.Background(), "pi4"))
	assert.Equal(t, []string{"apps/web"}, *evicted)
}

func TestDrainNode_WaitsForTerminatingPodsWithoutEvictingThemAgain(t *testing.T) {
	drainPoll = time.Millisecond
	now := metav1.Now()
	dying := pod("apps", "dying", "pi4", "ReplicaSet")
	dying.DeletionTimestamp = &now
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}}, dying)
	evicted := withEviction(cs)
	c := NewClientWithClientset(cs, nil, logrus.New())
	c.SetDrainTimeout(20 * time.Millisecond)

	err := c.DrainNode(context.Background(), "pi4")
	require.Error(t, err, "a pod that has not stopped yet means the node is not drained")
	assert.Contains(t, err.Error(), "1 pods still on pi4")
	assert.Empty(t, *evicted)
}

func TestNodeExists_FollowsTheNodeObject(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi4"}})
	c := NewClientWithClientset(cs, nil, logrus.New())
	ctx := context.Background()

	ok, err := c.NodeExists(ctx, "pi4")
	require.NoError(t, err)
	assert.True(t, ok)
	require.NoError(t, c.DeleteNode(ctx, "pi4"))
	ok, err = c.NodeExists(ctx, "pi4")
	require.NoError(t, err)
	assert.False(t, ok, "gone once deleted")
}

func TestListServerNodes_ReturnsOnlyServersWithTheirAddressAndReadiness(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	node := func(name, ip string, labels map[string]string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Status: corev1.NodeStatus{
				Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, LastTransitionTime: since}},
			}}
	}
	cs := fake.NewSimpleClientset(
		node("s1", "10.0.0.1", map[string]string{"node-role.kubernetes.io/control-plane": "true", "node-role.kubernetes.io/etcd": "true"}, corev1.ConditionTrue),
		node("s2", "10.0.0.2", map[string]string{"node-role.kubernetes.io/etcd": "true"}, corev1.ConditionUnknown),
		node("w1", "10.0.0.3", nil, corev1.ConditionTrue),
	)
	c := NewClientWithClientset(cs, nil, logrus.New())
	got, err := c.ListServerNodes(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2, "the worker is not a server")
	byName := map[string]ServerNode{}
	for _, n := range got {
		byName[n.Name] = n
	}
	assert.True(t, byName["s1"].Ready)
	assert.Equal(t, "10.0.0.1", byName["s1"].InternalIP)
	assert.False(t, byName["s2"].Ready, "unknown is not ready")
	assert.Equal(t, since.Time, byName["s2"].ReadySince)
}

func TestNodeKubeletVersion_IsWhatTheKubeletReported(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "s1"},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.34.13+k3s1"}}})
	c := NewClientWithClientset(cs, nil, logrus.New())
	v, err := c.NodeKubeletVersion(context.Background(), "s1")
	require.NoError(t, err)
	assert.Equal(t, "v1.34.13+k3s1", v)
	_, err = c.NodeKubeletVersion(context.Background(), "missing")
	assert.Error(t, err)
}

func TestNodeStates_ReadyAndVersionOfEveryNode(t *testing.T) {
	ready := func(s corev1.ConditionStatus) []corev1.NodeCondition {
		return []corev1.NodeCondition{{Type: corev1.NodeReady, Status: s}}
	}
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: corev1.NodeStatus{Conditions: ready(corev1.ConditionTrue), NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.34.12+k3s1"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Status: corev1.NodeStatus{Conditions: ready(corev1.ConditionUnknown)}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "c"}},
	)
	got, err := NewClientWithClientset(cs, nil, logrus.New()).NodeStates(context.Background())
	require.NoError(t, err)
	assert.Equal(t, NodeState{Ready: true, KubeletVersion: "v1.34.12+k3s1"}, got["a"])
	assert.False(t, got["b"].Ready, "Unknown is not ready")
	assert.False(t, got["c"].Ready, "no condition is not ready")
	assert.Len(t, got, 3)
}
