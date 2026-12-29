package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RolloutCordonAnnotation marks a node that a rollout cordoned itself. The value
// is the rollout's id. It lives on the Kubernetes node, so it survives a
// restart of the controller.
const RolloutCordonAnnotation = "pi-controller.io/rollout-cordoned"

// CordonForRollout cordons a node for a rollout. A node that is already
// unschedulable was cordoned by someone else (maintenance, a failing disk): it
// is left alone and gets no mark, so the rollout will not uncordon it later.
func (c *Client) CordonForRollout(ctx context.Context, nodeName, owner string) error {
	if owner == "" {
		return errors.New("a rollout cordon needs the rollout id")
	}
	node, err := c.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %s: %w", nodeName, err)
	}
	if node.Spec.Unschedulable {
		return nil
	}
	node.Spec.Unschedulable = true
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[RolloutCordonAnnotation] = owner
	// one update: the cordon and its mark are never apart
	if _, err := c.clientset.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("cordon node %s: %w", nodeName, err)
	}
	return nil
}

// UncordonForRollout makes a node schedulable again only when this rollout
// cordoned it, and removes the mark. Any other node is left as it is.
func (c *Client) UncordonForRollout(ctx context.Context, nodeName, owner string) error {
	node, err := c.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %s: %w", nodeName, err)
	}
	if node.Annotations[RolloutCordonAnnotation] != owner || owner == "" {
		return nil
	}
	node.Spec.Unschedulable = false
	delete(node.Annotations, RolloutCordonAnnotation)
	if _, err := c.clientset.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("uncordon node %s: %w", nodeName, err)
	}
	return nil
}

// EtcdHealthy asks the API server whether it can reach etcd (its own /readyz/etcd
// check). An answer that cannot be had counts as not healthy.
func (c *Client) EtcdHealthy(ctx context.Context) error {
	rc := c.clientset.Discovery().RESTClient()
	if rc == nil {
		return errors.New("etcd health is unknown: no API connection to ask")
	}
	body, err := rc.Get().AbsPath("/readyz/etcd").DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("etcd is not healthy or cannot be read: %w", err)
	}
	if s := strings.TrimSpace(string(body)); s != "ok" {
		return fmt.Errorf("etcd readiness answered %q", s)
	}
	return nil
}
