package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const explorerCallTimeout = 30 * time.Second

// KubeExplorerClient is what the controller can do inside a cluster.
// *k8s.Client satisfies it.
type KubeExplorerClient interface {
	ListNamespaces(ctx context.Context) ([]k8s.NamespaceInfo, error)
	ListPodDetails(ctx context.Context, namespace string) ([]k8s.PodDetail, error)
	PodLogs(ctx context.Context, namespace, pod, container string, tail int64) (string, error)
	DeletePod(ctx context.Context, namespace, name string) error
	DeleteProjectNamespace(ctx context.Context, name string) error
	ListWorkloads(ctx context.Context, namespace string) ([]k8s.WorkloadInfo, error)
	ListServices(ctx context.Context, namespace string) ([]k8s.ServiceInfo, error)
	ApplyManifest(ctx context.Context, manifest []byte, defaultNamespace string) ([]k8s.AppliedObject, error)
	InstallHelmChart(ctx context.Context, spec k8s.HelmChartSpec) error
	ListHelmReleases(ctx context.Context) ([]k8s.HelmRelease, error)
	UninstallHelmChart(ctx context.Context, name string) error
	GetServerVersion(ctx context.Context) (string, error)
	StreamPodLogs(ctx context.Context, namespace, pod, container string, opts k8s.LogStreamOptions) (io.ReadCloser, error)
	ListResourceTypes(ctx context.Context) ([]k8s.ResourceType, error)
	ListResources(ctx context.Context, ref k8s.ResourceRef, namespace string) ([]k8s.ResourceSummary, error)
	GetResourceYAML(ctx context.Context, ref k8s.ResourceRef, namespace, name string) (string, error)
	DeleteResource(ctx context.Context, ref k8s.ResourceRef, namespace, name string) error
	ScaleResource(ctx context.Context, ref k8s.ResourceRef, namespace, name string, replicas int32) error
	RestartResource(ctx context.Context, ref k8s.ResourceRef, namespace, name string) error
	SetNodeSchedulable(ctx context.Context, name string, schedulable bool) error
	ListEvents(ctx context.Context, namespace string) ([]k8s.EventInfo, error)
	NodeMetrics(ctx context.Context) (*k8s.Usage, error)
	PodMetrics(ctx context.Context, namespace string) (*k8s.Usage, error)
	DescribePod(ctx context.Context, namespace, name string) (*k8s.PodDescription, error)
	DescribeNode(ctx context.Context, name string) (*k8s.NodeDescription, error)
	DescribeWorkload(ctx context.Context, kind, namespace, name string) (*k8s.WorkloadDescription, error)
	NetworkTopology(ctx context.Context) (*k8s.NetworkTopology, error)
}

// KubeExplorerFactory builds a client from a kubeconfig.
type KubeExplorerFactory func(kubeconfig []byte) (KubeExplorerClient, error)

// DefaultKubeExplorerFactory connects to the real Kubernetes API.
func DefaultKubeExplorerFactory(kubeconfig []byte) (KubeExplorerClient, error) {
	l := logrus.New()
	l.SetLevel(logrus.WarnLevel)
	return k8s.NewClientFromKubeconfig(kubeconfig, l)
}

// KubeAPIError is an error the cluster's own API answered with, such as a
// manifest it rejected. The REST layer passes its status and message on.
type KubeAPIError struct {
	Status  int
	Message string
}

func (e *KubeAPIError) Error() string { return e.Message }

// ClusterExplorer lets users look inside a cluster and deploy to it: browse
// pods and services, read logs, apply manifests and install Helm charts. It
// also hands out the cluster's kubeconfig.
type ClusterExplorer struct {
	db      *storage.Database
	logger  logger.Interface
	factory KubeExplorerFactory
}

// NewClusterExplorer creates an explorer; a nil factory talks to real clusters.
func NewClusterExplorer(db *storage.Database, log logger.Interface, factory KubeExplorerFactory) *ClusterExplorer {
	if factory == nil {
		factory = DefaultKubeExplorerFactory
	}
	return &ClusterExplorer{db: db, logger: log.WithField("service", "cluster-explorer"), factory: factory}
}

// Kubeconfig returns the cluster's admin kubeconfig as YAML. It grants full
// control of the cluster, so callers must be admins.
func (s *ClusterExplorer) Kubeconfig(clusterID uint) ([]byte, error) {
	c, err := s.cluster(clusterID)
	if err != nil {
		return nil, err
	}
	return decodeKubeconfig(c)
}

func (s *ClusterExplorer) cluster(id uint) (*models.Cluster, error) {
	var c models.Cluster
	if err := s.db.DB().First(&c, id).Error; err != nil {
		return nil, notFoundOr(err, "cluster")
	}
	if c.KubeConfig == "" {
		return nil, fmt.Errorf("%w: cluster %q has no Kubernetes API yet", ErrConflict, c.Name)
	}
	return &c, nil
}

func decodeKubeconfig(c *models.Cluster) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("stored kubeconfig is not valid: %w", err)
	}
	return raw, nil
}

// kubeconfigs returns the stored kubeconfig first and then one per other server of an HA cluster.
func (s *ClusterExplorer) kubeconfigs(clusterID uint) ([][]byte, error) {
	c, err := s.cluster(clusterID)
	if err != nil {
		return nil, err
	}
	raw, err := decodeKubeconfig(c)
	if err != nil {
		return nil, err
	}
	configs := [][]byte{raw}
	for _, endpoint := range otherServerEndpoints(s.db, c) {
		configs = append(configs, []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint)))
	}
	return configs, nil
}

// explore runs fn against the cluster. The stored kubeconfig points at the first
// server; when that one cannot be reached, the other servers of an HA cluster
// serve the same API, so they are tried too.
func explore[T any](ctx context.Context, s *ClusterExplorer, clusterID uint, fn func(context.Context, KubeExplorerClient) (T, error)) (T, error) {
	var zero T
	configs, err := s.kubeconfigs(clusterID)
	if err != nil {
		return zero, err
	}

	var lastErr error
	for _, kc := range configs {
		client, err := s.factory(kc)
		if err != nil {
			lastErr = err
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, explorerCallTimeout)
		out, err := fn(callCtx, client)
		cancel()
		if err == nil {
			return out, nil
		}
		if !isConnectionError(err) {
			return zero, classifyKubeError(err)
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return zero, fmt.Errorf("%w: %v", ErrClusterUnreachable, lastErr)
}

// isConnectionError reports whether err means the API could not be reached,
// rather than the API answering with an error.
func isConnectionError(err error) bool {
	if _, _, isAPI := k8s.IsAPIError(err); isAPI {
		return false
	}
	var netErr net.Error
	var urlErr *url.Error
	return errors.As(err, &netErr) || errors.As(err, &urlErr) || errors.Is(err, context.DeadlineExceeded)
}

// classifyKubeError turns a Kubernetes API answer into a KubeAPIError.
func classifyKubeError(err error) error {
	if status, msg, ok := k8s.IsAPIError(err); ok {
		var partial *k8s.ApplyError
		if errors.As(err, &partial) {
			msg = partial.Error()
		}
		// Server-side apply reports a manifest whose values have the wrong type
		// (replicas: "two") as an internal error, but it is the manifest's fault.
		if status == http.StatusInternalServerError && strings.Contains(msg, "typed patch object") {
			status = http.StatusUnprocessableEntity
		}
		return &KubeAPIError{Status: status, Message: msg}
	}
	// Our own validation, such as a bad Helm chart spec.
	return fmt.Errorf("%w: %v", ErrInvalidInput, err)
}

// Namespaces lists the cluster's namespaces.
func (s *ClusterExplorer) Namespaces(ctx context.Context, id uint) ([]k8s.NamespaceInfo, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.NamespaceInfo, error) {
		return c.ListNamespaces(ctx)
	})
}

// Pods lists pods in a namespace, or all of them when namespace is empty.
func (s *ClusterExplorer) Pods(ctx context.Context, id uint, namespace string) ([]k8s.PodDetail, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.PodDetail, error) {
		return c.ListPodDetails(ctx, namespace)
	})
}

// Logs returns the tail of a pod container's log.
func (s *ClusterExplorer) Logs(ctx context.Context, id uint, namespace, pod, container string, tail int64) (string, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (string, error) {
		return c.PodLogs(ctx, namespace, pod, container, tail)
	})
}

// DeletePod deletes a pod, which its controller normally replaces.
func (s *ClusterExplorer) DeletePod(ctx context.Context, id uint, namespace, name string) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.DeletePod(ctx, namespace, name)
	})
	return err
}

// DeleteProjectNamespace removes a namespace a project created, with everything in it.
// Namespaces the controller did not label are refused.
func (s *ClusterExplorer) DeleteProjectNamespace(ctx context.Context, id uint, name string) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.DeleteProjectNamespace(ctx, name)
	})
	return err
}

// Workloads lists deployments, stateful sets and daemon sets.
func (s *ClusterExplorer) Workloads(ctx context.Context, id uint, namespace string) ([]k8s.WorkloadInfo, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.WorkloadInfo, error) {
		return c.ListWorkloads(ctx, namespace)
	})
}

// Services lists the cluster's Services.
func (s *ClusterExplorer) Services(ctx context.Context, id uint, namespace string) ([]k8s.ServiceInfo, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.ServiceInfo, error) {
		return c.ListServices(ctx, namespace)
	})
}

// Apply server-side-applies a YAML or JSON manifest to the cluster.
func (s *ClusterExplorer) Apply(ctx context.Context, id uint, manifest, namespace string) ([]k8s.AppliedObject, error) {
	if strings.TrimSpace(manifest) == "" {
		return nil, fmt.Errorf("%w: manifest is empty", ErrInvalidInput)
	}
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.AppliedObject, error) {
		return c.ApplyManifest(ctx, []byte(manifest), namespace)
	})
}

// InstallChart installs or upgrades a Helm chart.
func (s *ClusterExplorer) InstallChart(ctx context.Context, id uint, spec k8s.HelmChartSpec) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.InstallHelmChart(ctx, spec)
	})
	if errors.Is(err, k8s.ErrHelmChartNotOurs) {
		return fmt.Errorf("%w: %s", ErrConflict, err.Error())
	}
	return err
}

// ServerVersion returns the cluster's Kubernetes version, such as "v1.33.4+k3s1".
func (s *ClusterExplorer) ServerVersion(ctx context.Context, id uint) (string, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (string, error) {
		return c.GetServerVersion(ctx)
	})
}

// Charts lists the Helm charts installed in the cluster.
// NetworkTopology reads a cluster's nodes, services, ingresses and policy counts.
func (s *ClusterExplorer) NetworkTopology(ctx context.Context, id uint) (*k8s.NetworkTopology, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.NetworkTopology, error) {
		return c.NetworkTopology(ctx)
	})
}

func (s *ClusterExplorer) Charts(ctx context.Context, id uint) ([]k8s.HelmRelease, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.HelmRelease, error) {
		return c.ListHelmReleases(ctx)
	})
}

// RemoveChart uninstalls a Helm chart.
func (s *ClusterExplorer) RemoveChart(ctx context.Context, id uint, name string) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.UninstallHelmChart(ctx, name)
	})
	return err
}
