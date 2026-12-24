package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// Helm charts are installed through K3s's built-in helm-controller: the
// controller creates a HelmChart object, and K3s runs the helm install in a
// Job on the cluster. That needs no Helm binary or library here, and the
// release keeps being reconciled by the cluster itself.
const (
	helmNamespace = "kube-system"
	helmAPIGroup  = "helm.cattle.io"

	// managedByLabel marks the charts the controller installed, so that K3s's
	// own charts (traefik and its CRDs) are neither listed nor removable here.
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "pi-controller"
)

var helmChartGVR = schema.GroupVersionResource{Group: helmAPIGroup, Version: "v1", Resource: "helmcharts"}

// HelmChartSpec describes a chart to install.
type HelmChartSpec struct {
	// Name is the release name, a DNS label.
	Name string `json:"name"`
	// Chart is the chart name in Repo, or an oci:// or https:// chart URL.
	Chart string `json:"chart"`
	// Repo is the chart repository URL (not needed for oci:// or URL charts).
	Repo    string `json:"repo,omitempty"`
	Version string `json:"version,omitempty"`
	// Namespace is where the chart's resources go (default "default").
	Namespace       string `json:"namespace,omitempty"`
	CreateNamespace bool   `json:"create_namespace,omitempty"`
	// Values is YAML, the contents of a values file.
	Values string `json:"values,omitempty"`
}

// HelmRelease is a chart installed through the cluster's helm-controller.
type HelmRelease struct {
	Name      string `json:"name"`
	Chart     string `json:"chart"`
	Repo      string `json:"repo,omitempty"`
	Version   string `json:"version,omitempty"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"` // installing, deployed, failed or unknown
	// Message says why a release is failing, for example that its chart was not found.
	Message   string    `json:"message,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ValidateHelmChart checks a chart spec before it reaches the cluster.
func ValidateHelmChart(s *HelmChartSpec) error {
	s.Name = strings.TrimSpace(s.Name)
	s.Chart = strings.TrimSpace(s.Chart)
	s.Repo = strings.TrimSpace(s.Repo)
	if errs := validation.IsDNS1123Label(s.Name); len(errs) > 0 {
		return fmt.Errorf("release name %q must be lowercase letters, digits and dashes: %s", s.Name, errs[0])
	}
	if s.Chart == "" {
		return errors.New("chart is required")
	}
	direct := strings.HasPrefix(s.Chart, "oci://") || strings.HasPrefix(s.Chart, "https://") || strings.HasPrefix(s.Chart, "http://")
	if !direct && s.Repo == "" {
		return errors.New("repo is required unless the chart is an oci:// or https:// URL")
	}
	if s.Repo != "" {
		u, err := url.Parse(s.Repo)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("repo %q must be an http(s) URL", s.Repo)
		}
	}
	if s.Namespace != "" {
		if errs := validation.IsDNS1123Label(s.Namespace); len(errs) > 0 {
			return fmt.Errorf("namespace %q is not valid: %s", s.Namespace, errs[0])
		}
	}
	if strings.TrimSpace(s.Values) != "" {
		var v map[string]interface{}
		if err := yaml.Unmarshal([]byte(s.Values), &v); err != nil {
			return fmt.Errorf("values are not valid YAML: %w", err)
		}
	}
	return nil
}

// BuildHelmChart renders the HelmChart object that K3s installs.
func BuildHelmChart(s HelmChartSpec) (*unstructured.Unstructured, error) {
	if err := ValidateHelmChart(&s); err != nil {
		return nil, err
	}
	spec := map[string]interface{}{"chart": s.Chart}
	if s.Repo != "" {
		spec["repo"] = s.Repo
	}
	if s.Version != "" {
		spec["version"] = s.Version
	}
	ns := s.Namespace
	if ns == "" {
		ns = "default"
	}
	spec["targetNamespace"] = ns
	if s.CreateNamespace {
		spec["createNamespace"] = true
	}
	if strings.TrimSpace(s.Values) != "" {
		spec["valuesContent"] = s.Values
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": helmAPIGroup + "/v1",
		"kind":       "HelmChart",
		"metadata": map[string]interface{}{
			"name": s.Name, "namespace": helmNamespace,
			"labels": map[string]interface{}{managedByLabel: managedByValue},
		},
		"spec": spec,
	}}, nil
}

// ErrHelmChartNotOurs is returned when installing over a chart pi does not manage.
var ErrHelmChartNotOurs = errors.New("helm chart is not managed by pi")

// InstallHelmChart installs, or upgrades, a chart. It returns once the
// cluster has accepted the request; the install itself runs on the cluster.
// It refuses to replace a chart that pi did not install.
func (c *Client) InstallHelmChart(ctx context.Context, s HelmChartSpec) error {
	obj, err := BuildHelmChart(s)
	if err != nil {
		return err
	}
	// Never replace a chart pi did not install (K3s's own traefik, for example).
	// Carry on only when the chart is known not to exist; any other lookup
	// error stops the install.
	dyn, err := c.dynamicAccess()
	if err != nil {
		return err
	}
	existing, err := dyn.client.Resource(helmChartGVR).Namespace(helmNamespace).Get(ctx, obj.GetName(), metav1.GetOptions{})
	switch {
	case err == nil:
		if existing.GetLabels()[managedByLabel] != managedByValue {
			return fmt.Errorf("%w: a Helm chart named %q already exists and was not installed by pi", ErrHelmChartNotOurs, obj.GetName())
		}
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		// nothing to protect (no Helm controller is reported by the apply below)
	default:
		return fmt.Errorf("could not check for an existing Helm chart %q: %w", obj.GetName(), err)
	}
	if _, err := c.applyObjects(ctx, []*unstructured.Unstructured{obj}, helmNamespace); err != nil {
		if strings.Contains(err.Error(), "no resource type") {
			return errors.New("this cluster has no Helm controller (K3s must not be started with --disable-helm-controller)")
		}
		return err
	}
	return nil
}

// ListHelmReleases lists the charts installed through the helm-controller.
func (c *Client) ListHelmReleases(ctx context.Context) ([]HelmRelease, error) {
	dyn, err := c.dynamicAccess()
	if err != nil {
		return nil, err
	}
	list, err := dyn.client.Resource(helmChartGVR).Namespace(helmNamespace).List(ctx, metav1.ListOptions{LabelSelector: managedByLabel + "=" + managedByValue})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return []HelmRelease{}, nil
		}
		return nil, fmt.Errorf("failed to list helm charts: %w", err)
	}
	out := make([]HelmRelease, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, c.helmRelease(ctx, &list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (c *Client) helmRelease(ctx context.Context, o *unstructured.Unstructured) HelmRelease {
	field := func(k string) string { v, _, _ := unstructured.NestedString(o.Object, "spec", k); return v }
	status, msg := c.helmStatus(ctx, o.GetName())
	return HelmRelease{
		Name: o.GetName(), Chart: field("chart"), Repo: field("repo"), Version: field("version"),
		Namespace: field("targetNamespace"), Status: status, Message: msg, CreatedAt: o.GetCreationTimestamp().Time,
	}
}

// helmStatus reads the outcome of the helm-controller's install Job. The Job
// retries a failing install, either with a new pod or by restarting the
// container inside the same pod (K3s does the latter), so a failed attempt is
// a failed pod or a restarted container.
func (c *Client) helmStatus(ctx context.Context, name string) (string, string) {
	job, err := c.clientset.BatchV1().Jobs(helmNamespace).Get(ctx, "helm-install-"+name, metav1.GetOptions{})
	if err != nil {
		return "unknown", ""
	}
	if job.Status.Succeeded > 0 {
		return "deployed", ""
	}
	pods := c.jobPods(ctx, job.Name)
	attempts := job.Status.Failed
	for i := range pods {
		for _, cs := range pods[i].Status.ContainerStatuses {
			attempts += cs.RestartCount
		}
	}
	if attempts == 0 {
		return "installing", ""
	}
	return "failed", c.helmFailure(ctx, pods, attempts)
}

func (c *Client) jobPods(ctx context.Context, job string) []corev1.Pod {
	list, err := c.clientset.CoreV1().Pods(helmNamespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return nil
	}
	return list.Items
}

// helmFailure explains a failing install from the end of its newest pod's log.
func (c *Client) helmFailure(ctx context.Context, pods []corev1.Pod, attempts int32) string {
	msg := fmt.Sprintf("the install failed %d time(s) and is being retried", attempts)
	if len(pods) == 0 {
		return msg
	}
	newest := pods[0]
	for _, p := range pods[1:] {
		if p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}
	// While a container waits to restart, its log is the failed attempt's.
	logs, err := c.PodLogs(ctx, helmNamespace, newest.Name, "", 3)
	if err != nil || strings.TrimSpace(logs) == "" {
		return msg
	}
	return msg + ": " + strings.TrimSpace(logs)
}

// UninstallHelmChart removes a chart installed through the helm-controller;
// the controller then uninstalls the release.
func (c *Client) UninstallHelmChart(ctx context.Context, name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("release name %q is not valid", name)
	}
	dyn, err := c.dynamicAccess()
	if err != nil {
		return err
	}
	chart, err := dyn.client.Resource(helmChartGVR).Namespace(helmNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to remove helm chart %q: %w", name, err)
	}
	if chart.GetLabels()[managedByLabel] != managedByValue {
		return fmt.Errorf("%q was not installed by the controller (K3s or you installed it directly), so it is not removed here", name)
	}
	if err := dyn.client.Resource(helmChartGVR).Namespace(helmNamespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("failed to remove helm chart %q: %w", name, err)
	}
	return nil
}
