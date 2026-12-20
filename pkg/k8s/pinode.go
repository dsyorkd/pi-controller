package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// PiNode is a custom resource, one per node, that shows the state of the
// node's pi agent inside the cluster: whether it answers, when it last did, and
// whether the node is in upgrade mode. `kubectl get pinodes` lists them.
const (
	PiNodeGroup   = "pi-controller.io"
	PiNodeVersion = "v1alpha1"
	PiNodeKind    = "PiNode"
)

var piNodeGVR = schema.GroupVersionResource{Group: PiNodeGroup, Version: PiNodeVersion, Resource: "pinodes"}

// PiNodeCRD is the CustomResourceDefinition for PiNode. It is cluster scoped
// and has no status subresource: the control plane is the only writer and sets
// the whole object in one apply.
const PiNodeCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: pinodes.pi-controller.io
spec:
  group: pi-controller.io
  scope: Cluster
  names:
    kind: PiNode
    listKind: PiNodeList
    plural: pinodes
    singular: pinode
    shortNames: [pin]
  versions:
    - name: v1alpha1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
      additionalPrinterColumns:
        - {name: Phase, type: string, jsonPath: .status.phase}
        - {name: Agent, type: boolean, jsonPath: .status.agentReachable}
        - {name: Last heartbeat, type: date, jsonPath: .status.lastHeartbeat}
        - {name: Upgrade until, type: date, jsonPath: .status.maintenanceUntil}
        - {name: Message, type: string, priority: 1, jsonPath: .status.message}
`

// PiNode phases.
const (
	PiNodePhaseHealthy     = "Healthy"     // the agent answers
	PiNodePhaseUpgrading   = "Upgrading"   // upgrade mode: the agent may be down without consequence
	PiNodePhaseUnreachable = "Unreachable" // the agent is silent; the grace period is running
	PiNodePhaseRemoving    = "Removing"    // the grace period is over; the node is being removed
)

// PiNodeState is what the control plane publishes for a node.
type PiNodeState struct {
	Name             string // the Kubernetes node name, also the resource name
	Phase            string
	Message          string
	AgentReachable   bool
	LastHeartbeat    *time.Time
	MaintenanceUntil *time.Time
	RemoveAfter      *time.Time // when a silent agent costs the node its place
	GraceSeconds     int
}

func (s PiNodeState) object() *unstructured.Unstructured {
	status := map[string]interface{}{
		"phase":          s.Phase,
		"agentReachable": s.AgentReachable,
		"message":        s.Message,
	}
	for k, t := range map[string]*time.Time{
		"lastHeartbeat":    s.LastHeartbeat,
		"maintenanceUntil": s.MaintenanceUntil,
		"removeAfter":      s.RemoveAfter,
	} {
		if t != nil {
			status[k] = t.UTC().Format(time.RFC3339)
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": PiNodeGroup + "/" + PiNodeVersion,
		"kind":       PiNodeKind,
		"metadata":   map[string]interface{}{"name": s.Name},
		"spec":       map[string]interface{}{"nodeName": s.Name, "gracePeriodSeconds": int64(s.GraceSeconds)},
		"status":     status,
	}}
}

// EnsurePiNodeCRD installs the PiNode definition (a no-op when it is current).
func (c *Client) EnsurePiNodeCRD(ctx context.Context) error {
	if _, err := c.ApplyManifest(ctx, []byte(PiNodeCRD), ""); err != nil {
		return fmt.Errorf("install the PiNode definition: %w", err)
	}
	return nil
}

// SyncPiNode creates or updates the PiNode for a node.
func (c *Client) SyncPiNode(ctx context.Context, s PiNodeState) error {
	raw, err := json.Marshal(s.object().Object)
	if err != nil {
		return err
	}
	if _, err := c.ApplyManifest(ctx, raw, ""); err != nil {
		return fmt.Errorf("sync PiNode %s: %w", s.Name, err)
	}
	return nil
}

// DeletePiNode removes the PiNode of a node that has left the cluster.
func (c *Client) DeletePiNode(ctx context.Context, name string) error {
	d, err := c.dynamicAccess()
	if err != nil {
		return err
	}
	err = d.client.Resource(piNodeGVR).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete PiNode %s: %w", name, err)
	}
	return nil
}
