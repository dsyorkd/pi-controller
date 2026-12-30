package k8s

import (
	"context"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConditionInfo is one entry of an object's status conditions.
type ConditionInfo struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// ContainerDetail is one container of a pod: what runs, its state and what it may use.
// Environment values are deliberately not included.
type ContainerDetail struct {
	Name        string   `json:"name"`
	Image       string   `json:"image"`
	Ready       bool     `json:"ready"`
	Restarts    int32    `json:"restarts"`
	State       string   `json:"state"`
	StateReason string   `json:"state_reason,omitempty"`
	LastExit    string   `json:"last_exit,omitempty"`
	CPURequest  string   `json:"cpu_request,omitempty"`
	CPULimit    string   `json:"cpu_limit,omitempty"`
	MemRequest  string   `json:"memory_request,omitempty"`
	MemLimit    string   `json:"memory_limit,omitempty"`
	Ports       []string `json:"ports"`
	Init        bool     `json:"init,omitempty"`
}

// PodDescription is the detail page of a pod.
type PodDescription struct {
	PodDetail
	Owner      string            `json:"owner,omitempty"`
	QoS        string            `json:"qos"`
	Labels     map[string]string `json:"labels,omitempty"`
	Containers []ContainerDetail `json:"container_details"`
	Conditions []ConditionInfo   `json:"conditions"`
	Events     []EventInfo       `json:"events"`
}

// NodeDescription is the detail page of a Kubernetes node: what it offers and how much is promised.
type NodeDescription struct {
	Name           string            `json:"name"`
	Ready          bool              `json:"ready"`
	Roles          []string          `json:"roles"`
	Schedulable    bool              `json:"schedulable"`
	KubeletVersion string            `json:"kubelet_version"`
	OS             string            `json:"os"`
	Arch           string            `json:"arch"`
	Kernel         string            `json:"kernel"`
	Runtime        string            `json:"container_runtime"`
	Addresses      []string          `json:"addresses"`
	Taints         []string          `json:"taints"`
	Labels         map[string]string `json:"labels,omitempty"`
	CPUCapacity    int64             `json:"cpu_capacity_millicores"`
	CPURequested   int64             `json:"cpu_requested_millicores"`
	MemCapacity    int64             `json:"memory_capacity_bytes"`
	MemRequested   int64             `json:"memory_requested_bytes"`
	PodCapacity    int64             `json:"pod_capacity"`
	PodCount       int               `json:"pod_count"`
	Conditions     []ConditionInfo   `json:"conditions"`
	Pods           []PodDetail       `json:"pods"`
}

// WorkloadDescription is the detail page of a Deployment, StatefulSet or DaemonSet.
type WorkloadDescription struct {
	WorkloadInfo
	Strategy   string          `json:"strategy"`
	Updated    int32           `json:"updated"`
	Available  int32           `json:"available"`
	Rollout    string          `json:"rollout"` // complete, progressing or stalled
	Selector   string          `json:"selector"`
	Conditions []ConditionInfo `json:"conditions"`
	Pods       []PodDetail     `json:"pods"`
	Events     []EventInfo     `json:"events"`
}

func conditionsOf[T any](cs []T, f func(T) ConditionInfo) []ConditionInfo {
	out := make([]ConditionInfo, 0, len(cs))
	for _, c := range cs {
		out = append(out, f(c))
	}
	return out
}

// DescribePod returns a pod's containers, conditions and recent events.
func (c *Client) DescribePod(ctx context.Context, namespace, name string) (*PodDescription, error) {
	p, err := c.clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	d := &PodDescription{PodDetail: podDetail(p), QoS: string(p.Status.QOSClass), Labels: p.Labels}
	if len(p.OwnerReferences) > 0 {
		d.Owner = p.OwnerReferences[0].Kind + "/" + p.OwnerReferences[0].Name
	}
	status := map[string]corev1.ContainerStatus{}
	for _, s := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		status[s.Name] = s
	}
	add := func(list []corev1.Container, init bool) {
		for _, ctr := range list {
			d.Containers = append(d.Containers, containerDetail(ctr, status[ctr.Name], init))
		}
	}
	add(p.Spec.InitContainers, true)
	add(p.Spec.Containers, false)
	d.Conditions = conditionsOf(p.Status.Conditions, func(c corev1.PodCondition) ConditionInfo {
		return ConditionInfo{Type: string(c.Type), Status: string(c.Status), Reason: c.Reason, Message: c.Message}
	})
	d.Events = c.eventsFor(ctx, namespace, "Pod", name)
	return d, nil
}

func containerDetail(ctr corev1.Container, st corev1.ContainerStatus, init bool) ContainerDetail {
	d := ContainerDetail{Name: ctr.Name, Image: ctr.Image, Ready: st.Ready, Restarts: st.RestartCount, Init: init, Ports: []string{}, State: "waiting"}
	switch {
	case st.State.Running != nil:
		d.State = "running"
	case st.State.Terminated != nil:
		d.State, d.StateReason = "terminated", st.State.Terminated.Reason
	case st.State.Waiting != nil:
		d.StateReason = st.State.Waiting.Reason
	}
	if t := st.LastTerminationState.Terminated; t != nil {
		d.LastExit = fmt.Sprintf("%s (exit %d)", t.Reason, t.ExitCode)
	}
	q := func(r corev1.ResourceList, n corev1.ResourceName) string {
		if v, ok := r[n]; ok {
			return v.String()
		}
		return ""
	}
	d.CPURequest, d.CPULimit = q(ctr.Resources.Requests, corev1.ResourceCPU), q(ctr.Resources.Limits, corev1.ResourceCPU)
	d.MemRequest, d.MemLimit = q(ctr.Resources.Requests, corev1.ResourceMemory), q(ctr.Resources.Limits, corev1.ResourceMemory)
	for _, p := range ctr.Ports {
		d.Ports = append(d.Ports, fmt.Sprintf("%d/%s", p.ContainerPort, p.Protocol))
	}
	return d
}

// eventsFor lists the events about one object, oldest first, at most the last 50.
func (c *Client) eventsFor(ctx context.Context, namespace, kind, name string) []EventInfo {
	list, err := c.clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.name=" + name})
	out := []EventInfo{}
	if err != nil {
		return out
	}
	for _, e := range list.Items {
		if e.InvolvedObject.Name != name || e.InvolvedObject.Kind != kind {
			continue
		}
		seen := e.LastTimestamp.Time
		if seen.IsZero() {
			seen = e.EventTime.Time
		}
		if seen.IsZero() {
			seen = e.CreationTimestamp.Time
		}
		out = append(out, EventInfo{Type: e.Type, Reason: e.Reason, Message: e.Message, Object: kind + "/" + name, Count: e.Count, LastSeen: seen, Namespace: namespace})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.Before(out[j].LastSeen) })
	if len(out) > 50 {
		out = out[len(out)-50:]
	}
	return out
}

// DescribeNode returns a node's capacity, how much the pods on it request, and those pods.
func (c *Client) DescribeNode(ctx context.Context, name string) (*NodeDescription, error) {
	n, err := c.clientset.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	d := nodeDescription(n)
	pods, err := c.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
	if err != nil {
		return nil, fmt.Errorf("failed to list the pods on %s: %w", name, err)
	}
	addNodePods(d, name, pods.Items)
	return d, nil
}

// nodeDescription fills in everything about a node that its own object says.
func nodeDescription(n *corev1.Node) *NodeDescription {
	info := n.Status.NodeInfo
	d := &NodeDescription{
		Name: n.Name, Schedulable: !n.Spec.Unschedulable, Labels: n.Labels,
		KubeletVersion: info.KubeletVersion, OS: info.OSImage, Arch: info.Architecture,
		Kernel: info.KernelVersion, Runtime: info.ContainerRuntimeVersion,
		Roles: nodeRoles(n.Labels), Addresses: []string{}, Taints: []string{},
	}
	for _, a := range n.Status.Addresses {
		d.Addresses = append(d.Addresses, string(a.Type)+" "+a.Address)
	}
	for _, t := range n.Spec.Taints {
		d.Taints = append(d.Taints, fmt.Sprintf("%s=%s:%s", t.Key, t.Value, t.Effect))
	}
	d.Conditions = conditionsOf(n.Status.Conditions, func(c corev1.NodeCondition) ConditionInfo {
		return ConditionInfo{Type: string(c.Type), Status: string(c.Status), Reason: c.Reason, Message: c.Message}
	})
	d.Ready = nodeIsReady(n)
	alloc := n.Status.Allocatable
	d.CPUCapacity, d.MemCapacity, d.PodCapacity = alloc.Cpu().MilliValue(), alloc.Memory().Value(), alloc.Pods().Value()
	return d
}

const nodeRolePrefix = "node-role.kubernetes.io/"

func nodeRoles(labels map[string]string) []string {
	roles := []string{}
	for k := range labels {
		if strings.HasPrefix(k, nodeRolePrefix) {
			roles = append(roles, strings.TrimPrefix(k, nodeRolePrefix))
		}
	}
	sort.Strings(roles)
	return roles
}

func nodeIsReady(n *corev1.Node) bool {
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// addNodePods lists the live pods bound to the node and totals what they request.
func addNodePods(d *NodeDescription, node string, pods []corev1.Pod) {
	d.Pods = []PodDetail{}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != node || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		d.PodCount++
		d.Pods = append(d.Pods, podDetail(p))
		for _, ctr := range p.Spec.Containers {
			d.CPURequested += ctr.Resources.Requests.Cpu().MilliValue()
			d.MemRequested += ctr.Resources.Requests.Memory().Value()
		}
	}
	sort.Slice(d.Pods, func(i, j int) bool { return d.Pods[i].Name < d.Pods[j].Name })
}

// workloadFacts is what each kind of workload says about itself, in one shape.
type workloadFacts struct {
	info      WorkloadInfo
	selector  *metav1.LabelSelector
	updated   int32
	available int32
	strategy  string
	conds     []ConditionInfo
	done      bool
}

func (c *Client) workloadFacts(ctx context.Context, kind, namespace, name string) (*workloadFacts, error) {
	switch kind {
	case "Deployment":
		o, err := c.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		info := workload("Deployment", o.ObjectMeta, replicas(o.Spec.Replicas), o.Status.ReadyReplicas, o.Spec.Template.Spec)
		return &workloadFacts{info: info, selector: o.Spec.Selector, updated: o.Status.UpdatedReplicas, available: o.Status.AvailableReplicas,
			strategy: string(o.Spec.Strategy.Type),
			conds: conditionsOf(o.Status.Conditions, func(c appsv1.DeploymentCondition) ConditionInfo {
				return ConditionInfo{Type: string(c.Type), Status: string(c.Status), Reason: c.Reason, Message: c.Message}
			}),
			done: o.Status.ObservedGeneration >= o.Generation && o.Status.UpdatedReplicas == info.Desired &&
				o.Status.Replicas == info.Desired && o.Status.AvailableReplicas == info.Desired}, nil
	case "StatefulSet":
		o, err := c.clientset.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		info := workload("StatefulSet", o.ObjectMeta, replicas(o.Spec.Replicas), o.Status.ReadyReplicas, o.Spec.Template.Spec)
		return &workloadFacts{info: info, selector: o.Spec.Selector, updated: o.Status.UpdatedReplicas, available: o.Status.AvailableReplicas,
			strategy: string(o.Spec.UpdateStrategy.Type), conds: []ConditionInfo{},
			done: o.Status.ObservedGeneration >= o.Generation && o.Status.UpdatedReplicas == info.Desired && o.Status.ReadyReplicas == info.Desired}, nil
	case "DaemonSet":
		o, err := c.clientset.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		info := daemonSet(*o)
		return &workloadFacts{info: info, selector: o.Spec.Selector, updated: o.Status.UpdatedNumberScheduled, available: o.Status.NumberAvailable,
			strategy: string(o.Spec.UpdateStrategy.Type), conds: []ConditionInfo{},
			done: o.Status.ObservedGeneration >= o.Generation && o.Status.UpdatedNumberScheduled == info.Desired && o.Status.NumberAvailable == info.Desired}, nil
	}
	return nil, fmt.Errorf("unsupported workload kind %q", kind)
}

// DescribeWorkload returns a Deployment, StatefulSet or DaemonSet with its pods and rollout state.
func (c *Client) DescribeWorkload(ctx context.Context, kind, namespace, name string) (*WorkloadDescription, error) {
	f, err := c.workloadFacts(ctx, kind, namespace, name)
	if err != nil {
		return nil, err
	}
	d := &WorkloadDescription{WorkloadInfo: f.info, Strategy: f.strategy, Updated: f.updated, Available: f.available,
		Conditions: f.conds, Pods: []PodDetail{}, Rollout: rolloutState(f.done, f.conds)}
	if f.selector != nil {
		sel, err := metav1.LabelSelectorAsSelector(f.selector)
		if err != nil {
			return nil, fmt.Errorf("invalid selector: %w", err)
		}
		d.Selector = sel.String()
		pods, err := c.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: d.Selector})
		if err != nil {
			return nil, fmt.Errorf("failed to list pods: %w", err)
		}
		for i := range pods.Items {
			d.Pods = append(d.Pods, podDetail(&pods.Items[i]))
		}
		sort.Slice(d.Pods, func(i, j int) bool { return d.Pods[i].Name < d.Pods[j].Name })
	}
	d.Events = c.eventsFor(ctx, namespace, kind, name)
	return d, nil
}

func rolloutState(done bool, conds []ConditionInfo) string {
	switch {
	case done:
		return "complete"
	case rolloutStalled(conds):
		return "stalled"
	}
	return "progressing"
}

// rolloutStalled reports a Deployment whose progress deadline has passed, as kubectl rollout status does.
func rolloutStalled(conds []ConditionInfo) bool {
	for _, c := range conds {
		if c.Type == "Progressing" && c.Status == "False" && c.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}
