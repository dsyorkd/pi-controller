package k8s

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func podOn(node, ns, name string, labels map[string]string, cpu string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-abc"}}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{
			Name: "app", Image: "nginx:1.27", Ports: []corev1.ContainerPort{{ContainerPort: 80, Protocol: "TCP"}},
			Env: []corev1.EnvVar{{Name: "TOKEN", Value: "do-not-show"}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, QOSClass: corev1.PodQOSBurstable, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", Ready: true, RestartCount: 2,
			State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}},
		}}},
	}
}

func TestDescribePod_ContainersAndEvents(t *testing.T) {
	ev := func(name, kind, obj string) *corev1.Event {
		return &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "d"}, Reason: "Pulled", Message: "ok",
			InvolvedObject: corev1.ObjectReference{Kind: kind, Name: obj}}
	}
	c := exploreClient(podOn("n1", "d", "web-1", map[string]string{"app": "web"}, "100m"), ev("e1", "Pod", "web-1"), ev("e2", "Pod", "other"), ev("e3", "Node", "web-1"))
	d, err := c.DescribePod(context.Background(), "d", "web-1")
	require.NoError(t, err)
	assert.Equal(t, "ReplicaSet/web-abc", d.Owner)
	assert.Equal(t, "Burstable", d.QoS)
	require.Len(t, d.Containers, 1)
	ctr := d.Containers[0]
	assert.Equal(t, "running", ctr.State)
	assert.Equal(t, "100m", ctr.CPURequest)
	assert.Equal(t, "128Mi", ctr.MemLimit)
	assert.Equal(t, "OOMKilled (exit 137)", ctr.LastExit)
	assert.Equal(t, []string{"80/TCP"}, ctr.Ports)
	require.Len(t, d.Events, 1, "only this pod's events")
	b, _ := jsonString(d)
	assert.NotContains(t, b, "do-not-show", "environment values are never sent")
}

func TestDescribeNode_CapacityAndRequests(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{"node-role.kubernetes.io/control-plane": "true"}},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Value: "v", Effect: "NoSchedule"}}},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourcePods: resource.MustParse("110")},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Addresses:   []corev1.NodeAddress{{Type: "InternalIP", Address: "10.0.0.5"}},
		},
	}
	done := podOn("n1", "d", "done", nil, "1")
	done.Status.Phase = corev1.PodSucceeded
	c := exploreClient(node, podOn("n1", "d", "a", nil, "250m"), podOn("n1", "d", "b", nil, "750m"), podOn("n2", "d", "elsewhere", nil, "2"), done)
	d, err := c.DescribeNode(context.Background(), "n1")
	require.NoError(t, err)
	assert.True(t, d.Ready)
	assert.Equal(t, []string{"control-plane"}, d.Roles)
	assert.Equal(t, int64(4000), d.CPUCapacity)
	assert.Equal(t, int64(1000), d.CPURequested, "finished and other nodes' pods do not count")
	assert.Equal(t, 2, d.PodCount)
	assert.Equal(t, []string{"k=v:NoSchedule"}, d.Taints)
	assert.Equal(t, []string{"InternalIP 10.0.0.5"}, d.Addresses)
}

func TestDescribeWorkload_RolloutState(t *testing.T) {
	two := int32(2)
	dep := func(updated, avail int32, conds ...appsv1.DeploymentCondition) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "d", Generation: 3},
			Spec: appsv1.DeploymentSpec{Replicas: &two, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType}},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 2, ReadyReplicas: avail, UpdatedReplicas: updated, AvailableReplicas: avail, Conditions: conds},
		}
	}
	pods := []*corev1.Pod{podOn("n1", "d", "web-1", map[string]string{"app": "web"}, "1m"), podOn("n1", "d", "x", map[string]string{"app": "other"}, "1m")}
	run := func(d *appsv1.Deployment) *WorkloadDescription {
		c := exploreClient(d, pods[0], pods[1])
		out, err := c.DescribeWorkload(context.Background(), "Deployment", "d", "web")
		require.NoError(t, err)
		return out
	}
	done := run(dep(2, 2))
	assert.Equal(t, "complete", done.Rollout)
	assert.Equal(t, "RollingUpdate", done.Strategy)
	require.Len(t, done.Pods, 1, "only pods the selector matches")
	assert.Equal(t, "progressing", run(dep(1, 2)).Rollout)
	assert.Equal(t, "stalled", run(dep(1, 1, appsv1.DeploymentCondition{Type: "Progressing", Status: "False", Reason: "ProgressDeadlineExceeded"})).Rollout)

	_, err := exploreClient().DescribeWorkload(context.Background(), "CronJob", "d", "x")
	assert.Error(t, err)
}

func jsonString(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
