package adapters

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// KubeOps is the part of the Kubernetes client the rollout needs.
// *k8s.Client satisfies it.
type KubeOps interface {
	// CordonForRollout leaves an already cordoned node alone and marks one it
	// cordons itself; UncordonForRollout only undoes its own mark.
	CordonForRollout(ctx context.Context, nodeName, owner string) error
	UncordonForRollout(ctx context.Context, nodeName, owner string) error
	// EtcdHealthy errors unless etcd answers (unknown counts as not healthy).
	EtcdHealthy(ctx context.Context) error
	DrainNode(ctx context.Context, nodeName string) error
	NodeNotReady(ctx context.Context, nodeName string) (bool, error)
	ListServerNodes(ctx context.Context) ([]k8s.ServerNode, error)
}

// Kube does the Kubernetes side of the rollout Cluster interface. The Kubernetes
// node name is the node's name.
type Kube struct {
	Ops KubeOps
	// Owner is the rollout's id; it marks the nodes this rollout cordoned.
	Owner        string
	Poll         time.Duration
	ReadyTimeout time.Duration
	// StableReads is how many reads in a row must show Ready (default 2), so a
	// node that has not yet noticed its own reboot does not pass.
	StableReads int
}

// Cordon marks the node unschedulable. A node someone else cordoned is left as it is.
func (k *Kube) Cordon(ctx context.Context, node string) error {
	return k.Ops.CordonForRollout(ctx, node, k.Owner)
}

// Uncordon makes the node schedulable again, but only if this rollout cordoned it.
func (k *Kube) Uncordon(ctx context.Context, node string) error {
	return k.Ops.UncordonForRollout(ctx, node, k.Owner)
}

// Drain evicts what should go, respecting disruption budgets.
func (k *Kube) Drain(ctx context.Context, node string) error { return k.Ops.DrainNode(ctx, node) }

// WaitReady waits until Kubernetes sees the node Ready on several reads in a row.
func (k *Kube) WaitReady(ctx context.Context, node string) error {
	poll, timeout, need := k.Poll, k.ReadyTimeout, k.StableReads
	if poll <= 0 {
		poll = 3 * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if need <= 0 {
		need = 2
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ok := 0
	for {
		notReady, err := k.Ops.NodeNotReady(ctx, node)
		switch {
		case err == nil && !notReady:
			ok++
			if ok >= need {
				return nil
			}
		default:
			ok = 0
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not become Ready in time: %w", node, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// ServersHealthy errors unless etcd answers and every server other than except is
// Ready. Anything unknown counts as not healthy.
func (k *Kube) ServersHealthy(ctx context.Context, except string) error {
	if err := k.Ops.EtcdHealthy(ctx); err != nil {
		return err
	}
	servers, err := k.Ops.ListServerNodes(ctx)
	if err != nil {
		return fmt.Errorf("cannot read the servers: %w", err)
	}
	if len(servers) == 0 {
		return errors.New("Kubernetes lists no server nodes")
	}
	var bad []string
	for _, s := range servers {
		if s.Name != except && !s.Ready {
			bad = append(bad, s.Name)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("servers not Ready: %s", strings.Join(bad, ", "))
	}
	return nil
}
