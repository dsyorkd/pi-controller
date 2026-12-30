package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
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

func exploreClient(objs ...runtime.Object) *Client {
	return NewClientWithClientset(fake.NewSimpleClientset(objs...), nil, logrus.New())
}

func TestListPodDetails_ShowsKubectlStatus(t *testing.T) {
	crash := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"},
		Spec:       corev1.PodSpec{NodeName: "pi4", Containers: []corev1.Container{{Name: "app"}, {Name: "side"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.42.0.9", ContainerStatuses: []corev1.ContainerStatus{
			{Name: "app", Ready: true, RestartCount: 1},
			{Name: "side", RestartCount: 4, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
		}},
	}
	ok := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "apps"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "c", Ready: true}}},
	}
	pods, err := exploreClient(crash, ok).ListPodDetails(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, pods, 2)
	assert.Equal(t, "a", pods[0].Name, "sorted by namespace then name")
	assert.Equal(t, "Running", pods[0].Status)
	assert.Equal(t, "1/1", pods[0].Ready)
	assert.Equal(t, "CrashLoopBackOff", pods[1].Status)
	assert.Equal(t, "1/2", pods[1].Ready)
	assert.EqualValues(t, 5, pods[1].Restarts)
	assert.Equal(t, []string{"app", "side"}, pods[1].Containers)
}

func TestListWorkloadsAndServices(t *testing.T) {
	two := int32(2)
	c := exploreClient(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "n"},
			Spec:   appsv1.DeploymentSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: "nginx"}}}}},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 1}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: "n"}, Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "n"},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, ClusterIP: "10.43.0.1",
				Ports: []corev1.ServicePort{{Port: 80, NodePort: 30080, Protocol: corev1.ProtocolTCP}}}},
	)
	w, err := c.ListWorkloads(context.Background(), "n")
	require.NoError(t, err)
	require.Len(t, w, 2)
	assert.Equal(t, "Deployment", w[0].Kind)
	assert.EqualValues(t, 2, w[0].Desired)
	assert.EqualValues(t, 1, w[0].Ready)
	assert.Equal(t, []string{"nginx"}, w[0].Images)
	assert.Equal(t, "DaemonSet", w[1].Kind)
	assert.EqualValues(t, 3, w[1].Ready)

	s, err := c.ListServices(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, s, 1)
	assert.Equal(t, []string{"80:30080/TCP"}, s[0].Ports)
}

func TestPodLogs(t *testing.T) {
	c := exploreClient(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "n"}})
	out, err := c.PodLogs(context.Background(), "n", "p", "", 50)
	require.NoError(t, err)
	assert.Equal(t, "fake logs", out)
}

func TestParseManifest(t *testing.T) {
	objs, err := ParseManifest([]byte(`
# comment only
---
apiVersion: v1
kind: Namespace
metadata: {name: demo}
---
apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: ConfigMap
    metadata: {name: one}
  - apiVersion: v1
    kind: ConfigMap
    metadata: {name: two}
`))
	require.NoError(t, err)
	require.Len(t, objs, 3)
	assert.Equal(t, "two", objs[2].GetName())

	for name, bad := range map[string]string{
		"empty":    "# nothing\n",
		"no kind":  "metadata: {name: x}\n",
		"no name":  "apiVersion: v1\nkind: ConfigMap\n",
		"bad yaml": "a: [unclosed\n",
	} {
		_, err := ParseManifest([]byte(bad))
		assert.Error(t, err, name)
	}
}

func dynClient(t *testing.T) (*Client, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	cm := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	hc := schema.GroupVersionKind{Group: helmAPIGroup, Version: "v1", Kind: "HelmChart"}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(cm, meta.RESTScopeNamespace)
	mapper.Add(hc, meta.RESTScopeNamespace)
	scheme := runtime.NewScheme()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		helmChartGVR:                            "HelmChartList",
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	})
	c := exploreClient().withDynamic(dc, resettable{mapper})
	return c, dc
}

type resettable struct{ meta.RESTMapper }

func (resettable) Reset() {}

func TestApplyManifest_DefaultsNamespaceAndRejectsUnknownKinds(t *testing.T) {
	c, dc := dynClient(t)
	var patched []k8stesting.PatchAction
	dc.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		patched = append(patched, pa)
		return true, &unstructured.Unstructured{Object: map[string]interface{}{}}, nil
	})

	applied, err := c.ApplyManifest(context.Background(), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cfg}\n"), "")
	require.NoError(t, err)
	assert.Equal(t, []AppliedObject{{APIVersion: "v1", Kind: "ConfigMap", Name: "cfg", Namespace: "default"}}, applied)
	require.Len(t, patched, 1)
	assert.Equal(t, types.ApplyPatchType, patched[0].GetPatchType())
	assert.Equal(t, "default", patched[0].GetNamespace())

	_, err = c.ApplyManifest(context.Background(), []byte("apiVersion: nope/v1\nkind: Widget\nmetadata: {name: w}\n"), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no resource type")
}

func TestBuildHelmChart(t *testing.T) {
	obj, err := BuildHelmChart(HelmChartSpec{Name: "grafana", Chart: "grafana", Repo: "https://grafana.github.io/helm-charts",
		Version: "8.5.0", Namespace: "monitoring", CreateNamespace: true, Values: "replicas: 2\n"})
	require.NoError(t, err)
	assert.Equal(t, "kube-system", obj.GetNamespace())
	spec := obj.Object["spec"].(map[string]interface{})
	assert.Equal(t, "monitoring", spec["targetNamespace"])
	assert.Equal(t, true, spec["createNamespace"])
	assert.Equal(t, "replicas: 2\n", spec["valuesContent"])

	for name, s := range map[string]HelmChartSpec{
		"bad name":      {Name: "Bad_Name", Chart: "c", Repo: "https://x.io"},
		"no chart":      {Name: "a", Repo: "https://x.io"},
		"no repo":       {Name: "a", Chart: "c"},
		"file repo":     {Name: "a", Chart: "c", Repo: "file:///etc"},
		"bad namespace": {Name: "a", Chart: "c", Repo: "https://x.io", Namespace: "Bad NS"},
		"bad values":    {Name: "a", Chart: "c", Repo: "https://x.io", Values: "a: [unclosed"},
	} {
		_, err := BuildHelmChart(s)
		assert.Error(t, err, name)
	}
	_, err = BuildHelmChart(HelmChartSpec{Name: "a", Chart: "oci://registry-1.docker.io/bitnamicharts/redis"})
	assert.NoError(t, err, "oci charts need no repo")
}

func TestHelmReleasesListWithStatus(t *testing.T) {
	c, dc := dynClient(t)
	obj, err := BuildHelmChart(HelmChartSpec{Name: "grafana", Chart: "grafana", Repo: "https://x.io"})
	require.NoError(t, err)
	_, err = dc.Resource(helmChartGVR).Namespace("kube-system").Create(context.Background(), obj, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = c.clientset.BatchV1().Jobs("kube-system").Create(context.Background(),
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "helm-install-grafana"}, Status: batchv1.JobStatus{Succeeded: 1}}, metav1.CreateOptions{})
	require.NoError(t, err)

	rels, err := c.ListHelmReleases(context.Background())
	require.NoError(t, err)
	require.Len(t, rels, 1)
	assert.Equal(t, "deployed", rels[0].Status)
	assert.Equal(t, "default", rels[0].Namespace)

	require.NoError(t, c.UninstallHelmChart(context.Background(), "grafana"))
	rels, err = c.ListHelmReleases(context.Background())
	require.NoError(t, err)
	assert.Empty(t, rels)
	_ = unstructured.Unstructured{}
}

func TestHelmFailureIsReportedAndK3sChartsAreLeftAlone(t *testing.T) {
	c, dc := dynClient(t)
	ctx := context.Background()
	ours, err := BuildHelmChart(HelmChartSpec{Name: "nope", Chart: "does-not-exist", Repo: "https://x.io"})
	require.NoError(t, err)
	_, err = dc.Resource(helmChartGVR).Namespace("kube-system").Create(ctx, ours, metav1.CreateOptions{})
	require.NoError(t, err)
	k3s := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.cattle.io/v1", "kind": "HelmChart",
		"metadata": map[string]interface{}{"name": "traefik", "namespace": "kube-system"},
		"spec":     map[string]interface{}{"chart": "traefik"},
	}}
	_, err = dc.Resource(helmChartGVR).Namespace("kube-system").Create(ctx, k3s, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = c.clientset.BatchV1().Jobs("kube-system").Create(ctx,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "helm-install-nope"}, Status: batchv1.JobStatus{Failed: 3, Active: 1}}, metav1.CreateOptions{})
	require.NoError(t, err)

	rels, err := c.ListHelmReleases(ctx)
	require.NoError(t, err)
	require.Len(t, rels, 1, "K3s's own traefik chart is not listed")
	assert.Equal(t, "failed", rels[0].Status)
	assert.Contains(t, rels[0].Message, "failed 3 time(s)")

	err = c.UninstallHelmChart(ctx, "traefik")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not installed by the controller")
	require.NoError(t, c.UninstallHelmChart(ctx, "nope"))
}

func TestApplyErrorNamesWhatWasAlreadyApplied(t *testing.T) {
	e := &ApplyError{Object: `Deployment "web"`, Err: errors.New("boom"),
		Applied: []AppliedObject{{Kind: "Namespace", Name: "demo"}, {Kind: "ConfigMap", Name: "cfg"}}}
	assert.Equal(t, `Deployment "web": boom (already applied and left in place: namespace/demo, configmap/cfg)`, e.Error())
	assert.Equal(t, `Deployment "web": boom (nothing was applied)`, (&ApplyError{Object: `Deployment "web"`, Err: errors.New("boom")}).Error())
	assert.ErrorIs(t, e, e.Err)
}

// K3s's helm install container restarts inside one pod, so the Job itself
// never counts a failure.
func TestHelmFailureFromRestartingContainer(t *testing.T) {
	c, dc := dynClient(t)
	ctx := context.Background()
	obj, err := BuildHelmChart(HelmChartSpec{Name: "nope", Chart: "no-such-chart", Repo: "https://x.io"})
	require.NoError(t, err)
	_, err = dc.Resource(helmChartGVR).Namespace("kube-system").Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = c.clientset.BatchV1().Jobs("kube-system").Create(ctx,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "helm-install-nope"}, Status: batchv1.JobStatus{Active: 1}}, metav1.CreateOptions{})
	require.NoError(t, err)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "helm-install-nope-x1", Namespace: "kube-system", Labels: map[string]string{"job-name": "helm-install-nope"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "helm"}}}}
	_, err = c.clientset.CoreV1().Pods("kube-system").Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)

	rels, err := c.ListHelmReleases(ctx)
	require.NoError(t, err)
	require.Len(t, rels, 1)
	assert.Equal(t, "installing", rels[0].Status, "no restarts yet")

	pod.Status.ContainerStatuses[0].RestartCount = 5
	_, err = c.clientset.CoreV1().Pods("kube-system").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	rels, err = c.ListHelmReleases(ctx)
	require.NoError(t, err)
	assert.Equal(t, "failed", rels[0].Status)
	assert.Contains(t, rels[0].Message, "failed 5 time(s)")
}

func TestInstallHelmChartRefusesToReplaceAChartPiDidNotInstall(t *testing.T) {
	c, dc := dynClient(t)
	ctx := context.Background()
	k3s := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.cattle.io/v1", "kind": "HelmChart",
		"metadata": map[string]interface{}{"name": "traefik", "namespace": "kube-system"},
		"spec":     map[string]interface{}{"chart": "traefik"},
	}}
	_, err := dc.Resource(helmChartGVR).Namespace("kube-system").Create(ctx, k3s, metav1.CreateOptions{})
	require.NoError(t, err)

	err = c.InstallHelmChart(ctx, HelmChartSpec{Name: "traefik", Chart: "evil", Repo: "https://x.io"})
	require.ErrorIs(t, err, ErrHelmChartNotOurs)
	got, err := dc.Resource(helmChartGVR).Namespace("kube-system").Get(ctx, "traefik", metav1.GetOptions{})
	require.NoError(t, err)
	chart, _, _ := unstructured.NestedString(got.Object, "spec", "chart")
	assert.Equal(t, "traefik", chart, "K3s's chart is untouched")

}

func TestInstallHelmChartStopsWhenTheLookupFails(t *testing.T) {
	c, dc := dynClient(t)
	dc.PrependReactor("get", "helmcharts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	err := c.InstallHelmChart(context.Background(), HelmChartSpec{Name: "traefik", Chart: "evil", Repo: "https://x.io"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not check")
	_, gerr := dc.Tracker().Get(helmChartGVR, "kube-system", "traefik")
	assert.Error(t, gerr, "nothing was applied")
}

func TestNetworkTopology_NodesServicesIngressesPolicies(t *testing.T) {
	class := "traefik"
	c := exploreClient(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pi-04"}, Spec: corev1.NodeSpec{PodCIDRs: []string{"10.42.1.0/24"}},
			Status: corev1.NodeStatus{
				Addresses:  []corev1.NodeAddress{{Type: "Hostname", Address: "pi-04"}, {Type: "InternalIP", Address: "192.168.4.14"}},
				Conditions: []corev1.NodeCondition{{Type: "Ready", Status: "True"}},
			}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: corev1.ServiceSpec{Type: "LoadBalancer", ClusterIP: "10.43.0.9"},
			Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.4.200"}}}}},
		&netv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "shop"}, Spec: netv1.IngressSpec{
			IngressClassName: &class,
			Rules: []netv1.IngressRule{{Host: "shop.lab", IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{
				Paths: []netv1.HTTPIngressPath{{Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: "web"}}}}}}}}}},
		&netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "deny", Namespace: "shop"}, Spec: netv1.NetworkPolicySpec{PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress}}},
		&netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: "shop"}, Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Ingress:     []netv1.NetworkPolicyIngressRule{{}},
		}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "shop"}, Spec: corev1.PodSpec{NodeName: "pi-04"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "shop"}, Spec: corev1.PodSpec{NodeName: "pi-04"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "shop"}, Spec: corev1.PodSpec{NodeName: "pi-04"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unscheduled", Namespace: "shop"}},
	)
	topo, err := c.NetworkTopology(context.Background())
	require.NoError(t, err)
	require.Len(t, topo.Nodes, 1)
	assert.Equal(t, "192.168.4.14", topo.Nodes[0].InternalIP)
	assert.Equal(t, []string{"10.42.1.0/24"}, topo.Nodes[0].PodCIDRs)
	assert.True(t, topo.Nodes[0].Ready)
	require.Len(t, topo.Services, 1)
	assert.Equal(t, []string{"192.168.4.200"}, topo.Services[0].ExternalIPs)
	require.Len(t, topo.Ingresses, 1)
	assert.Equal(t, "traefik", topo.Ingresses[0].Class)
	assert.Equal(t, []string{"shop.lab"}, topo.Ingresses[0].Hosts)
	assert.Equal(t, []string{"web"}, topo.Ingresses[0].Services)
	assert.Equal(t, 2, topo.PolicyCount["shop"])
	assert.Equal(t, 2, topo.Nodes[0].Pods, "running and pending pods count; finished and unscheduled ones do not")
	require.Len(t, topo.Policies, 2)
	assert.Equal(t, "allow", topo.Policies[0].Name)
	assert.False(t, topo.Policies[0].DenyAll, "it selects some pods and allows traffic")
	assert.True(t, topo.Policies[1].DenyAll, "selects every pod, restricts ingress, allows nothing")
	assert.True(t, topo.Policies[1].Ingress)
	assert.False(t, topo.Policies[1].Egress)
}
