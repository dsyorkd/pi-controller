package services

import (
	"context"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// DescribePod returns a pod's containers, conditions and events.
func (s *ClusterExplorer) DescribePod(ctx context.Context, id uint, namespace, name string) (*k8s.PodDescription, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.PodDescription, error) {
		return c.DescribePod(ctx, namespace, name)
	})
}

// DescribeNode returns a Kubernetes node's capacity, requests and pods.
func (s *ClusterExplorer) DescribeNode(ctx context.Context, id uint, name string) (*k8s.NodeDescription, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.NodeDescription, error) {
		return c.DescribeNode(ctx, name)
	})
}

// DescribeWorkload returns a workload with its pods and rollout state.
func (s *ClusterExplorer) DescribeWorkload(ctx context.Context, id uint, kind, namespace, name string) (*k8s.WorkloadDescription, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (*k8s.WorkloadDescription, error) {
		return c.DescribeWorkload(ctx, kind, namespace, name)
	})
}
