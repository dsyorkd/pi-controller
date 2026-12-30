package services

import (
	"context"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// NodeUsage returns current CPU and memory use per Kubernetes node (Available is false without a metrics-server).
func (s *ClusterExplorer) NodeUsage(ctx context.Context, id uint) (*k8s.Usage, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.Usage, error) {
		return c.NodeMetrics(ctx)
	})
}

// PodUsage returns current CPU and memory use per pod.
func (s *ClusterExplorer) PodUsage(ctx context.Context, id uint, namespace string) (*k8s.Usage, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.Usage, error) {
		return c.PodMetrics(ctx, namespace)
	})
}
