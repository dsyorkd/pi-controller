package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// drainTimeout bounds how long DrainNode waits for pods to leave; drainPoll is
// how often it looks.
const drainTimeout = 2 * time.Minute

var drainPoll = 2 * time.Second

// SetDrainTimeout changes how long DrainNode waits for pods to leave.
func (c *Client) SetDrainTimeout(d time.Duration) { c.drainTimeout = d }

// evictable reports whether draining should evict the pod. DaemonSet pods would
// come straight back and mirror (static) pods cannot be evicted; finished pods
// need no eviction.
func evictable(p *corev1.Pod) bool {
	return p.DeletionTimestamp == nil && occupies(p)
}

// occupies reports whether the pod still counts as running on the node for a
// drain: evictable pods and those already terminating, which have not stopped.
func occupies(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}
	return true
}

// evictPods evicts the node's pods and reports how many are still there,
// pods already terminating included (they are not evicted again). A count of -1
// with an error means the pods could not be listed, which says nothing about
// whether any remain.
func (c *Client) evictPods(ctx context.Context, nodeName string) (int, error) {
	pods, err := c.clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return -1, fmt.Errorf("list pods on %s: %w", nodeName, err)
	}
	n := 0
	var errs []error
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != nodeName || !occupies(p) {
			continue
		}
		n++
		if !evictable(p) {
			continue // already terminating: wait for it
		}
		err := c.clientset.CoreV1().Pods(p.Namespace).EvictV1(ctx, &policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("evict %s/%s: %w", p.Namespace, p.Name, err))
		}
	}
	return n, errors.Join(errs...)
}

// DrainNode cordons the node, evicts its pods and waits (up to the drain
// timeout) for them to go. It returns an error when pods are still there at the
// end; callers decide whether that is fatal.
func (c *Client) DrainNode(ctx context.Context, nodeName string) error {
	if err := c.CordonNode(ctx, nodeName); err != nil {
		return fmt.Errorf("failed to cordon node: %w", err)
	}
	timeout := c.drainTimeout
	if timeout <= 0 {
		timeout = drainTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		n, err := c.evictPods(ctx, nodeName)
		if n == 0 && err == nil {
			c.logger.WithField("node_name", nodeName).Info("Node drained successfully")
			return nil
		}
		if time.Now().After(deadline) {
			if n < 0 {
				return fmt.Errorf("could not tell whether %s is drained: %w", nodeName, err)
			}
			if err != nil {
				return fmt.Errorf("%d pods still on %s: %w", n, nodeName, err)
			}
			return fmt.Errorf("%d pods still on %s after %s", n, nodeName, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(drainPoll):
		}
	}
}

// DeleteNode removes the node from the cluster, and with it the K3s node
// password record that would otherwise make K3s refuse the same name when the
// machine joins again. A node that is already gone is not an error.
func (c *Client) DeleteNode(ctx context.Context, nodeName string) error {
	err := c.clientset.CoreV1().Nodes().Delete(ctx, nodeName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete node %s: %w", nodeName, err)
	}
	err = c.clientset.CoreV1().Secrets("kube-system").Delete(ctx, nodeName+".node-password.k3s", metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete node password of %s: %w", nodeName, err)
	}
	return nil
}

// NodeNotReady reports whether Kubernetes itself sees the node as not serving:
// its Ready condition is False or Unknown, or the node is not registered. An
// error means Kubernetes could not be asked, which proves nothing either way.
func (c *Client) NodeNotReady(ctx context.Context, nodeName string) (bool, error) {
	n, err := c.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get node %s: %w", nodeName, err)
	}
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status != corev1.ConditionTrue, nil
		}
	}
	return true, nil
}

// NodeKubeletVersion is the version the node's kubelet last reported (for K3s, the
// K3s version, e.g. v1.34.13+k3s1). It is how a restart onto a new binary is told
// from a node that has not noticed its own restart yet.
func (c *Client) NodeKubeletVersion(ctx context.Context, nodeName string) (string, error) {
	n, err := c.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get node %s: %w", nodeName, err)
	}
	return n.Status.NodeInfo.KubeletVersion, nil
}

// NodeExists reports whether Kubernetes still has a Node object called nodeName.
func (c *Client) NodeExists(ctx context.Context, nodeName string) (bool, error) {
	_, err := c.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get node %s: %w", nodeName, err)
	}
	return true, nil
}

// ServerNode is a Kubernetes Node that is a control plane or etcd member.
type ServerNode struct {
	Name       string
	InternalIP string
	// Ready is true when the Ready condition is True. A node with no Ready
	// condition is not ready.
	Ready bool
	// ReadySince is when the Ready condition last changed (zero if unknown).
	ReadySince time.Time
}

// ListServerNodes returns the Nodes labelled as control plane, etcd or master, so
// the caller can count the members the cluster itself believes it has.
func (c *Client) ListServerNodes(ctx context.Context) ([]ServerNode, error) {
	list, err := c.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var out []ServerNode
	for i := range list.Items {
		n := &list.Items[i]
		_, cp := n.Labels["node-role.kubernetes.io/control-plane"]
		_, et := n.Labels["node-role.kubernetes.io/etcd"]
		_, ms := n.Labels["node-role.kubernetes.io/master"]
		if !cp && !et && !ms {
			continue
		}
		sn := ServerNode{Name: n.Name}
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				sn.InternalIP = a.Address
				break
			}
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady {
				sn.Ready = cond.Status == corev1.ConditionTrue
				sn.ReadySince = cond.LastTransitionTime.Time
			}
		}
		out = append(out, sn)
	}
	return out, nil
}

// NodeState is what Kubernetes says about one node.
type NodeState struct {
	Ready          bool
	KubeletVersion string
}

// NodeStates reads every node's Ready condition and kubelet version in one call.
func (c *Client) NodeStates(ctx context.Context) (map[string]NodeState, error) {
	list, err := c.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := make(map[string]NodeState, len(list.Items))
	for i := range list.Items {
		n := &list.Items[i]
		st := NodeState{KubeletVersion: n.Status.NodeInfo.KubeletVersion}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady {
				st.Ready = cond.Status == corev1.ConditionTrue
			}
		}
		out[n.Name] = st
	}
	return out, nil
}
