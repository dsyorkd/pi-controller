package services

import (
	"context"
	"fmt"
	"io"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// StreamLogs opens a pod's log as a stream, trying each server of an HA cluster in turn. Unlike the other
// explorer calls it has no per-call timeout, because a followed log stays open: the caller's context ends it.
func (s *ClusterExplorer) StreamLogs(ctx context.Context, id uint, namespace, pod, container string, opts k8s.LogStreamOptions) (io.ReadCloser, error) {
	configs, err := s.kubeconfigs(id)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, kc := range configs {
		client, err := s.factory(kc)
		if err != nil {
			lastErr = err
			continue
		}
		stream, err := client.StreamPodLogs(ctx, namespace, pod, container, opts)
		if err == nil {
			return stream, nil
		}
		if !isConnectionError(err) {
			return nil, classifyKubeError(err)
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("%w: %v", ErrClusterUnreachable, lastErr)
}
