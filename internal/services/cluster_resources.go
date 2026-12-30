package services

import (
	"context"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// ResourceTypes lists the kinds of object the cluster serves.
func (s *ClusterExplorer) ResourceTypes(ctx context.Context, id uint) ([]k8s.ResourceType, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.ResourceType, error) {
		return c.ListResourceTypes(ctx)
	})
}

// Resources lists objects of one kind.
func (s *ClusterExplorer) Resources(ctx context.Context, id uint, ref k8s.ResourceRef, namespace string) ([]k8s.ResourceSummary, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.ResourceSummary, error) {
		return c.ListResources(ctx, ref, namespace)
	})
}

// ResourceYAML returns one object as YAML (Secret values hidden).
func (s *ClusterExplorer) ResourceYAML(ctx context.Context, id uint, ref k8s.ResourceRef, namespace, name string) (string, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (string, error) {
		return c.GetResourceYAML(ctx, ref, namespace, name)
	})
}

// DeleteResource deletes one object.
func (s *ClusterExplorer) DeleteResource(ctx context.Context, id uint, ref k8s.ResourceRef, namespace, name string) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.DeleteResource(ctx, ref, namespace, name)
	})
	return err
}

// ScaleResource sets a workload's replica count.
func (s *ClusterExplorer) ScaleResource(ctx context.Context, id uint, ref k8s.ResourceRef, namespace, name string, replicas int32) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.ScaleResource(ctx, ref, namespace, name, replicas)
	})
	return err
}

// RestartResource does a rolling restart of a workload.
func (s *ClusterExplorer) RestartResource(ctx context.Context, id uint, ref k8s.ResourceRef, namespace, name string) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.RestartResource(ctx, ref, namespace, name)
	})
	return err
}

// SetNodeSchedulable cordons or uncordons a Kubernetes node.
func (s *ClusterExplorer) SetNodeSchedulable(ctx context.Context, id uint, node string, schedulable bool) error {
	_, err := explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) (struct{}, error) {
		return struct{}{}, c.SetNodeSchedulable(ctx, node, schedulable)
	})
	return err
}

// Events lists recent cluster events.
func (s *ClusterExplorer) Events(ctx context.Context, id uint, namespace string) ([]k8s.EventInfo, error) {
	return explore(ctx, s, id, func(ctx context.Context, c KubeExplorerClient) ([]k8s.EventInfo, error) {
		return c.ListEvents(ctx, namespace)
	})
}
