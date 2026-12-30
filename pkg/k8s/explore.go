package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ProjectLabel marks a namespace that a project made, so that the controller
// removes only what it created and never someone else's namespace.
const ProjectLabel = "pi-controller.io/project"

// ErrNotProjectNamespace is returned when asked to delete a namespace the controller did not create.
var ErrNotProjectNamespace = fmt.Errorf("namespace was not created by a project")

// maxLogBytes caps how much of a pod's log is returned in one call.
const maxLogBytes = 512 * 1024

// NamespaceInfo is a namespace in a cluster.
type NamespaceInfo struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// PodDetail describes a pod the way `kubectl get pods -o wide` does.
type PodDetail struct {
	Name       string    `json:"name"`
	Namespace  string    `json:"namespace"`
	Phase      string    `json:"phase"`
	Status     string    `json:"status"` // what kubectl shows, e.g. CrashLoopBackOff
	Ready      string    `json:"ready"`  // ready/total containers, e.g. 1/2
	Restarts   int32     `json:"restarts"`
	NodeName   string    `json:"node_name"`
	PodIP      string    `json:"pod_ip"`
	Containers []string  `json:"containers"`
	CreatedAt  time.Time `json:"created_at"`
}

// WorkloadInfo is a Deployment, StatefulSet or DaemonSet.
type WorkloadInfo struct {
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	Namespace string    `json:"namespace"`
	Ready     int32     `json:"ready"`
	Desired   int32     `json:"desired"`
	Images    []string  `json:"images"`
	CreatedAt time.Time `json:"created_at"`
}

// ServiceInfo is a Kubernetes Service.
type ServiceInfo struct {
	Name        string    `json:"name"`
	Namespace   string    `json:"namespace"`
	Type        string    `json:"type"`
	ClusterIP   string    `json:"cluster_ip"`
	ExternalIPs []string  `json:"external_ips"`
	Ports       []string  `json:"ports"`
	CreatedAt   time.Time `json:"created_at"`
}

// ListNamespaces lists the cluster's namespaces.
func (c *Client) ListNamespaces(ctx context.Context) ([]NamespaceInfo, error) {
	list, err := c.clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list namespaces: %w", err)
	}
	out := make([]NamespaceInfo, 0, len(list.Items))
	for _, ns := range list.Items {
		out = append(out, NamespaceInfo{Name: ns.Name, Status: string(ns.Status.Phase), CreatedAt: ns.CreationTimestamp.Time})
	}
	return out, nil
}

// DeleteProjectNamespace deletes a namespace that carries ProjectLabel, taking everything inside it along.
// Deletion is asynchronous: the namespace shows as Terminating until its contents are gone.
func (c *Client) DeleteProjectNamespace(ctx context.Context, name string) error {
	ns, err := c.clientset.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := ns.Labels[ProjectLabel]; !ok {
		return ErrNotProjectNamespace
	}
	if err := c.clientset.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// ListPodDetails lists pods in a namespace, or in every namespace when empty.
func (c *Client) ListPodDetails(ctx context.Context, namespace string) ([]PodDetail, error) {
	list, err := c.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods: %w", err)
	}
	out := make([]PodDetail, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, podDetail(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func podDetail(p *corev1.Pod) PodDetail {
	d := PodDetail{
		Name: p.Name, Namespace: p.Namespace, Phase: string(p.Status.Phase),
		NodeName: p.Spec.NodeName, PodIP: p.Status.PodIP, CreatedAt: p.CreationTimestamp.Time,
		Containers: []string{},
	}
	for _, ctr := range p.Spec.Containers {
		d.Containers = append(d.Containers, ctr.Name)
	}
	ready := 0
	for _, cs := range p.Status.ContainerStatuses {
		d.Restarts += cs.RestartCount
		if cs.Ready {
			ready++
		}
	}
	d.Ready = fmt.Sprintf("%d/%d", ready, len(p.Spec.Containers))
	d.Status = podStatus(p)
	return d
}

// podStatus mirrors what kubectl prints in the STATUS column.
func podStatus(p *corev1.Pod) string {
	if p.DeletionTimestamp != nil {
		return "Terminating"
	}
	status := string(p.Status.Phase)
	if p.Status.Reason != "" {
		status = p.Status.Reason
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "PodInitializing" {
			return "Init:" + w.Reason
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason
		}
		if t := cs.State.Terminated; t != nil && t.Reason != "" && p.Status.Phase != corev1.PodSucceeded {
			return t.Reason
		}
	}
	return status
}

// PodLogs returns the last tail lines of a container's log (all of it, up to a
// size cap, when tail is 0). An empty container picks the pod's only or first one.
func (c *Client) PodLogs(ctx context.Context, namespace, pod, container string, tail int64) (string, error) {
	opts := &corev1.PodLogOptions{Container: container, LimitBytes: ptr(int64(maxLogBytes))}
	if tail > 0 {
		opts.TailLines = &tail
	}
	stream, err := c.clientset.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to read logs of %s/%s: %w", namespace, pod, err)
	}
	defer stream.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(stream, maxLogBytes)); err != nil {
		return "", fmt.Errorf("failed to read logs of %s/%s: %w", namespace, pod, err)
	}
	return buf.String(), nil
}

// LogStreamOptions says how to read a container's log as a stream.
type LogStreamOptions struct {
	Tail       int64
	Follow     bool
	Previous   bool // the log of the container's previous run, for one that crashed and restarted
	Timestamps bool
}

// StreamPodLogs opens a container's log as a stream; with Follow it stays open and delivers new lines until
// ctx ends. The caller closes the stream.
func (c *Client) StreamPodLogs(ctx context.Context, namespace, pod, container string, o LogStreamOptions) (io.ReadCloser, error) {
	opts := &corev1.PodLogOptions{Container: container, Follow: o.Follow, Previous: o.Previous, Timestamps: o.Timestamps}
	if o.Tail > 0 {
		opts.TailLines = &o.Tail
	}
	stream, err := c.clientset.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read logs of %s/%s: %w", namespace, pod, err)
	}
	return stream, nil
}

// ListWorkloads lists Deployments, StatefulSets and DaemonSets.
func (c *Client) ListWorkloads(ctx context.Context, namespace string) ([]WorkloadInfo, error) {
	var out []WorkloadInfo
	deps, err := c.clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list deployments: %w", err)
	}
	for _, d := range deps.Items {
		out = append(out, workload("Deployment", d.ObjectMeta, replicas(d.Spec.Replicas), d.Status.ReadyReplicas, d.Spec.Template.Spec))
	}
	sets, err := c.clientset.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list statefulsets: %w", err)
	}
	for _, s := range sets.Items {
		out = append(out, workload("StatefulSet", s.ObjectMeta, replicas(s.Spec.Replicas), s.Status.ReadyReplicas, s.Spec.Template.Spec))
	}
	dss, err := c.clientset.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list daemonsets: %w", err)
	}
	for _, d := range dss.Items {
		out = append(out, daemonSet(d))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func daemonSet(d appsv1.DaemonSet) WorkloadInfo {
	return workload("DaemonSet", d.ObjectMeta, d.Status.DesiredNumberScheduled, d.Status.NumberReady, d.Spec.Template.Spec)
}

func replicas(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func workload(kind string, m metav1.ObjectMeta, desired, ready int32, spec corev1.PodSpec) WorkloadInfo {
	images := []string{}
	for _, ctr := range spec.Containers {
		images = append(images, ctr.Image)
	}
	return WorkloadInfo{Kind: kind, Name: m.Name, Namespace: m.Namespace, Ready: ready, Desired: desired, Images: images, CreatedAt: m.CreationTimestamp.Time}
}

// ListServices lists Services in a namespace, or every namespace when empty.
func (c *Client) ListServices(ctx context.Context, namespace string) ([]ServiceInfo, error) {
	list, err := c.clientset.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list services: %w", err)
	}
	out := make([]ServiceInfo, 0, len(list.Items))
	for _, s := range list.Items {
		info := ServiceInfo{
			Name: s.Name, Namespace: s.Namespace, Type: string(s.Spec.Type), ClusterIP: s.Spec.ClusterIP,
			ExternalIPs: append([]string{}, s.Spec.ExternalIPs...), Ports: []string{}, CreatedAt: s.CreationTimestamp.Time,
		}
		for _, ing := range s.Status.LoadBalancer.Ingress {
			if ing.IP != "" {
				info.ExternalIPs = append(info.ExternalIPs, ing.IP)
			} else if ing.Hostname != "" {
				info.ExternalIPs = append(info.ExternalIPs, ing.Hostname)
			}
		}
		for _, p := range s.Spec.Ports {
			port := fmt.Sprintf("%d/%s", p.Port, p.Protocol)
			if p.NodePort != 0 {
				port = fmt.Sprintf("%d:%d/%s", p.Port, p.NodePort, p.Protocol)
			}
			info.Ports = append(info.Ports, port)
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func ptr[T any](v T) *T { return &v }
