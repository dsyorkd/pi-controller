package k8s

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// maxResourceList caps how many objects one list call returns.
const maxResourceList = 1000

// lastAppliedAnnotation holds a full copy of the object as `kubectl apply` last saw it,
// Secret values included, so it is never shown.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// ErrProtectedObject is returned when a delete would remove something the controller will not remove from here.
var ErrProtectedObject = errors.New("this object is protected and cannot be deleted from here")

// protectedNamespaces always stay, whatever their labels.
var protectedNamespaces = map[string]bool{"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true}

// restartAnnotation is what `kubectl rollout restart` sets.
const restartAnnotation = "kubectl.kubernetes.io/restartedAt"

// ResourceRef names one kind of object in the cluster (what kubectl calls a resource).
type ResourceRef struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

// ResourceType is a kind of object the cluster serves, found by discovery.
type ResourceType struct {
	ResourceRef
	Kind       string   `json:"kind"`
	Namespaced bool     `json:"namespaced"`
	Verbs      []string `json:"verbs"`
}

// ResourceSummary is one row of a generic object list.
type ResourceSummary struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// EventInfo is a cluster event, newest last.
type EventInfo struct {
	Type      string    `json:"type"`
	Reason    string    `json:"reason"`
	Message   string    `json:"message"`
	Object    string    `json:"object"`
	Count     int32     `json:"count"`
	LastSeen  time.Time `json:"last_seen"`
	Namespace string    `json:"namespace"`
}

// ListResourceTypes lists the kinds the cluster serves that can be listed and read.
func (c *Client) ListResourceTypes(ctx context.Context) ([]ResourceType, error) {
	if c.clientset == nil {
		return nil, errors.New("client has no clientset")
	}
	_, lists, err := c.clientset.Discovery().ServerGroupsAndResources()
	if len(lists) == 0 && err != nil {
		return nil, err
	}
	// A broken aggregated API (metrics-server down) makes discovery partial; what answered is still useful.
	var out []ResourceType
	for _, l := range lists {
		gv, perr := schema.ParseGroupVersion(l.GroupVersion)
		if perr != nil {
			continue
		}
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !hasVerb(r.Verbs, "list") || !hasVerb(r.Verbs, "get") {
				continue
			}
			out = append(out, ResourceType{
				ResourceRef: ResourceRef{Group: gv.Group, Version: gv.Version, Resource: r.Name},
				Kind:        r.Kind, Namespaced: r.Namespaced, Verbs: r.Verbs,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Resource < out[j].Resource
	})
	return out, nil
}

func hasVerb(verbs []string, v string) bool {
	for _, x := range verbs {
		if x == v {
			return true
		}
	}
	return false
}

// resourceAccess is the part of a dynamic resource client this file uses.
type resourceAccess interface {
	List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)
	Get(context.Context, string, metav1.GetOptions, ...string) (*unstructured.Unstructured, error)
	Delete(context.Context, string, metav1.DeleteOptions, ...string) error
	Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (*unstructured.Unstructured, error)
}

func (c *Client) resourceFor(ref ResourceRef, namespace string) (resourceAccess, error) {
	if ref.Version == "" || ref.Resource == "" {
		return nil, errors.New("resource version and name are required")
	}
	dyn, err := c.dynamicAccess()
	if err != nil {
		return nil, err
	}
	gvr := schema.GroupVersionResource{Group: ref.Group, Version: ref.Version, Resource: ref.Resource}
	if namespace == "" {
		return dyn.client.Resource(gvr), nil
	}
	return dyn.client.Resource(gvr).Namespace(namespace), nil
}

// ListResources lists objects of one kind; an empty namespace means all of them.
func (c *Client) ListResources(ctx context.Context, ref ResourceRef, namespace string) ([]ResourceSummary, error) {
	res, err := c.resourceFor(ref, namespace)
	if err != nil {
		return nil, err
	}
	list, err := res.List(ctx, metav1.ListOptions{Limit: maxResourceList})
	if err != nil {
		return nil, err
	}
	out := make([]ResourceSummary, 0, len(list.Items))
	for i := range list.Items {
		o := &list.Items[i]
		out = append(out, ResourceSummary{Name: o.GetName(), Namespace: o.GetNamespace(), Labels: o.GetLabels(), CreatedAt: o.GetCreationTimestamp().Time})
	}
	return out, nil
}

// GetResourceYAML returns one object as YAML for viewing and editing. The
// noisy managedFields are dropped; Secret values are never sent (only their
// key names), because viewing must not be a way around the admin-only kubeconfig.
func (c *Client) GetResourceYAML(ctx context.Context, ref ResourceRef, namespace, name string) (string, error) {
	res, err := c.resourceFor(ref, namespace)
	if err != nil {
		return "", err
	}
	o, err := res.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	unstructured.RemoveNestedField(o.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(o.Object, "metadata", "annotations", lastAppliedAnnotation)
	if len(o.GetAnnotations()) == 0 {
		unstructured.RemoveNestedField(o.Object, "metadata", "annotations")
	}
	if o.GetKind() == "Secret" && ref.Group == "" {
		for _, field := range []string{"data", "stringData"} {
			if m, ok, _ := unstructured.NestedMap(o.Object, field); ok {
				for k := range m {
					m[k] = HiddenSecretValue
				}
				_ = unstructured.SetNestedMap(o.Object, m, field)
			}
		}
	}
	b, err := yaml.Marshal(o.Object)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DeleteResource deletes one object, in the background like kubectl delete.
func (c *Client) DeleteResource(ctx context.Context, ref ResourceRef, namespace, name string) error {
	res, err := c.resourceFor(ref, namespace)
	if err != nil {
		return err
	}
	if err := c.guardDelete(ctx, res, ref, name); err != nil {
		return err
	}
	policy := metav1.DeletePropagationBackground
	return res.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &policy})
}

// guardDelete applies the rules the dedicated project removal has to the generic delete:
// a namespace goes only when a project made it (and never a system one), and a CRD, which
// takes every object of its kind with it, is not deleted from here at all.
func (c *Client) guardDelete(ctx context.Context, res resourceAccess, ref ResourceRef, name string) error {
	switch {
	case ref.Group == "" && ref.Resource == "namespaces":
		if protectedNamespaces[name] {
			return fmt.Errorf("%w: namespace %s is a system namespace", ErrProtectedObject, name)
		}
		o, err := res.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if _, ok := o.GetLabels()[ProjectLabel]; !ok {
			return ErrNotProjectNamespace
		}
	case ref.Group == "apiextensions.k8s.io" && ref.Resource == "customresourcedefinitions":
		return fmt.Errorf("%w: deleting a custom resource definition would delete every object of that kind", ErrProtectedObject)
	}
	return nil
}

// ScaleResource sets the replica count of a Deployment, StatefulSet or ReplicaSet.
func (c *Client) ScaleResource(ctx context.Context, ref ResourceRef, namespace, name string, replicas int32) error {
	if ref.Group != "apps" || (ref.Resource != "deployments" && ref.Resource != "statefulsets" && ref.Resource != "replicasets") {
		return errors.New("only deployments, statefulsets and replicasets can be scaled")
	}
	if replicas < 0 || replicas > 1000 {
		return errors.New("replicas must be between 0 and 1000")
	}
	res, err := c.resourceFor(ref, namespace)
	if err != nil {
		return err
	}
	_, err = res.Patch(ctx, name, types.MergePatchType, []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas)), metav1.PatchOptions{})
	return err
}

// RestartResource does a rolling restart of a Deployment, StatefulSet or DaemonSet.
func (c *Client) RestartResource(ctx context.Context, ref ResourceRef, namespace, name string) error {
	if ref.Group != "apps" || (ref.Resource != "deployments" && ref.Resource != "statefulsets" && ref.Resource != "daemonsets") {
		return errors.New("only deployments, statefulsets and daemonsets can be restarted")
	}
	res, err := c.resourceFor(ref, namespace)
	if err != nil {
		return err
	}
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, restartAnnotation, time.Now().UTC().Format(time.RFC3339))
	_, err = res.Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

// SetNodeSchedulable cordons (false) or uncordons (true) a node.
func (c *Client) SetNodeSchedulable(ctx context.Context, name string, schedulable bool) error {
	res, err := c.resourceFor(ResourceRef{Version: "v1", Resource: "nodes"}, "")
	if err != nil {
		return err
	}
	_, err = res.Patch(ctx, name, types.MergePatchType, []byte(fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, !schedulable)), metav1.PatchOptions{})
	return err
}

// ListEvents returns recent events (oldest first), optionally for one namespace.
func (c *Client) ListEvents(ctx context.Context, namespace string) ([]EventInfo, error) {
	res, err := c.resourceFor(ResourceRef{Version: "v1", Resource: "events"}, namespace)
	if err != nil {
		return nil, err
	}
	list, err := res.List(ctx, metav1.ListOptions{Limit: maxResourceList})
	if err != nil {
		return nil, err
	}
	out := make([]EventInfo, 0, len(list.Items))
	for i := range list.Items {
		o := &list.Items[i]
		str := func(f ...string) string { s, _, _ := unstructured.NestedString(o.Object, f...); return s }
		count, _, _ := unstructured.NestedInt64(o.Object, "count")
		seen := o.GetCreationTimestamp().Time
		if t, err := time.Parse(time.RFC3339, str("lastTimestamp")); err == nil {
			seen = t
		}
		out = append(out, EventInfo{
			Type: str("type"), Reason: str("reason"), Message: str("message"),
			Object: str("involvedObject", "kind") + "/" + str("involvedObject", "name"),
			Count:  int32(count), LastSeen: seen, Namespace: o.GetNamespace(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.Before(out[j].LastSeen) })
	return out, nil
}
