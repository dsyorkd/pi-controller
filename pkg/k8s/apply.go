package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
)

const (
	// fieldManager names the controller as the owner of applied fields.
	fieldManager = "pi-controller"
	// maxManifestObjects bounds one apply so a typo can't flood the API.
	maxManifestObjects = 200
)

// AppliedObject reports what happened to one object of an applied manifest.
type AppliedObject struct {
	APIVersion string `json:"api_version"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace,omitempty"`
}

// ApplyError is a manifest that failed partway. Objects before the failing
// one stay applied, and the message says which.
type ApplyError struct {
	Object  string
	Applied []AppliedObject
	Err     error
}

func (e *ApplyError) Error() string {
	if len(e.Applied) == 0 {
		return fmt.Sprintf("%s: %v (nothing was applied)", e.Object, e.Err)
	}
	names := make([]string, len(e.Applied))
	for i, o := range e.Applied {
		names[i] = strings.ToLower(o.Kind) + "/" + o.Name
	}
	return fmt.Sprintf("%s: %v (already applied and left in place: %s)", e.Object, e.Err, strings.Join(names, ", "))
}

func (e *ApplyError) Unwrap() error { return e.Err }

// dynamicAccess gives a Client generic, kind-agnostic access to the API.
type dynamicAccess struct {
	mu     sync.Mutex
	client dynamic.Interface
	mapper meta.ResettableRESTMapper
}

// withDynamic installs a dynamic client and REST mapper (tests fake them).
func (c *Client) withDynamic(client dynamic.Interface, mapper meta.ResettableRESTMapper) *Client {
	c.dyn = &dynamicAccess{client: client, mapper: mapper}
	return c
}

func (c *Client) dynamicAccess() (*dynamicAccess, error) {
	if c.dyn != nil {
		return c.dyn, nil
	}
	if c.config == nil {
		return nil, errors.New("client has no REST config")
	}
	dc, err := dynamic.NewForConfig(c.config)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(c.config)
	if err != nil {
		return nil, fmt.Errorf("failed to create discovery client: %w", err)
	}
	c.dyn = &dynamicAccess{client: dc, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disc))}
	return c.dyn, nil
}

// ParseManifest splits YAML or JSON (one or many documents, `kind: List`
// included) into objects.
func ParseManifest(data []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var objs []*unstructured.Unstructured
	for {
		var raw map[string]interface{}
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid manifest: %w", err)
		}
		if len(raw) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{Object: raw}
		if obj.IsList() {
			if err := obj.EachListItem(func(o runtime.Object) error {
				item, ok := o.(*unstructured.Unstructured)
				if !ok {
					return errors.New("unexpected list item")
				}
				objs = append(objs, item)
				return nil
			}); err != nil {
				return nil, fmt.Errorf("invalid manifest: %w", err)
			}
			continue
		}
		objs = append(objs, obj)
	}
	if len(objs) == 0 {
		return nil, errors.New("manifest contains no objects")
	}
	if len(objs) > maxManifestObjects {
		return nil, fmt.Errorf("manifest has %d objects; the limit is %d", len(objs), maxManifestObjects)
	}
	for i, o := range objs {
		if o.GetAPIVersion() == "" || o.GetKind() == "" {
			return nil, fmt.Errorf("object %d has no apiVersion or kind", i+1)
		}
		if o.GetName() == "" {
			return nil, fmt.Errorf("%s object %d has no metadata.name", o.GetKind(), i+1)
		}
	}
	return objs, nil
}

// ApplyManifest server-side-applies every object of a manifest, like
// `kubectl apply --server-side`. Objects without a namespace go to
// defaultNamespace (the cluster's "default" when that is empty). Objects are
// applied in order, so a manifest may create a CRD before using it.
func (c *Client) ApplyManifest(ctx context.Context, manifest []byte, defaultNamespace string) ([]AppliedObject, error) {
	objs, err := ParseManifest(manifest)
	if err != nil {
		return nil, err
	}
	return c.applyObjects(ctx, objs, defaultNamespace)
}

func (c *Client) applyObjects(ctx context.Context, objs []*unstructured.Unstructured, defaultNamespace string) ([]AppliedObject, error) {
	// Checked up front so that nothing is applied before the refusal.
	for _, obj := range objs {
		if err := rejectHiddenSecret(obj); err != nil {
			return nil, err
		}
	}
	dyn, err := c.dynamicAccess()
	if err != nil {
		return nil, err
	}
	if defaultNamespace == "" {
		defaultNamespace = "default"
	}
	applied := make([]AppliedObject, 0, len(objs))
	for _, obj := range objs {
		if err := dyn.apply(ctx, obj, defaultNamespace); err != nil {
			err = sanitizeSecretError(obj, err)
			return applied, &ApplyError{Object: fmt.Sprintf("%s %q", obj.GetKind(), obj.GetName()), Applied: applied, Err: err}
		}
		applied = append(applied, AppliedObject{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Name: obj.GetName(), Namespace: obj.GetNamespace()})
	}
	return applied, nil
}

func (d *dynamicAccess) resource(obj *unstructured.Unstructured, defaultNamespace string) (dynamic.ResourceInterface, error) {
	gvk := obj.GroupVersionKind()
	d.mu.Lock()
	mapping, err := d.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		// The kind may have been installed since discovery was cached.
		d.mapper.Reset()
		mapping, err = d.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	}
	d.mu.Unlock()
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, fmt.Errorf("the cluster has no resource type %s (is its CRD installed?)", gvk.GroupKind())
		}
		return nil, err
	}
	if mapping.Scope.Name() == meta.RESTScopeNameRoot {
		return d.client.Resource(mapping.Resource), nil
	}
	if obj.GetNamespace() == "" {
		obj.SetNamespace(defaultNamespace)
	}
	return d.client.Resource(mapping.Resource).Namespace(obj.GetNamespace()), nil
}

func (d *dynamicAccess) apply(ctx context.Context, obj *unstructured.Unstructured, defaultNamespace string) error {
	res, err := d.resource(obj, defaultNamespace)
	if err != nil {
		return err
	}
	data, err := obj.MarshalJSON()
	if err != nil {
		return err
	}
	force := true
	_, err = res.Patch(ctx, obj.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	return err
}

// IsAPIError reports whether err came from the Kubernetes API (as opposed to
// failing to reach it), and with which HTTP status.
func IsAPIError(err error) (int, string, bool) {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		s := status.Status()
		return int(s.Code), s.Message, true
	}
	return 0, "", false
}

// HiddenSecretValue is what the object viewer shows in place of a Secret value.
const HiddenSecretValue = "<hidden>"

// rejectHiddenSecret refuses a Secret that still carries the viewer's placeholder, so
// saving an edited copy of a Secret can never overwrite the real values with it.
func rejectHiddenSecret(obj *unstructured.Unstructured) error {
	if obj.GetKind() != "Secret" || obj.GetAPIVersion() != "v1" {
		return nil
	}
	for _, field := range []string{"data", "stringData"} {
		m, _, _ := unstructured.NestedMap(obj.Object, field)
		for k, v := range m {
			if v == HiddenSecretValue {
				return fmt.Errorf("Secret %q key %q still has the hidden placeholder: replace it with the real value or remove the key", obj.GetName(), k)
			}
		}
	}
	return nil
}

// sanitizeSecretError replaces the cluster's own error for a Secret with one that names the
// Secret and the fields at fault but never repeats the cluster's text, because that text can
// quote the value that was rejected. Errors that are not the API's answer pass through.
func sanitizeSecretError(obj *unstructured.Unstructured, err error) error {
	if obj.GetKind() != "Secret" || obj.GetAPIVersion() != "v1" {
		return err
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return err
	}
	s := status.Status()
	msg := fmt.Sprintf("the cluster rejected Secret %q (HTTP %d)", obj.GetName(), s.Code)
	if s.Details != nil {
		var fields []string
		for _, c := range s.Details.Causes {
			if c.Field != "" {
				fields = append(fields, safeField(c.Field))
			}
		}
		if len(fields) > 0 {
			msg += "; check: " + strings.Join(fields, ", ")
		}
	}
	return errors.New(msg + ". The details are not shown because they can quote a secret value")
}

// safeField keeps a field path to plain path characters so that it cannot carry free text.
func safeField(f string) string {
	var b strings.Builder
	for _, r := range f {
		if r == '.' || r == '[' || r == ']' || r == '-' || r == '_' || r == '/' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
