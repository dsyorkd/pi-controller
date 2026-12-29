package adapters

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// EtcdProber asks one server node's agent about its own etcd member. The node is
// given by its Kubernetes (and pi-controller) name.
type EtcdProber interface {
	EtcdHealth(ctx context.Context, node string) (*pb.EtcdHealth, error)
}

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
	// NodeKubeletVersion is the version the node's kubelet last reported.
	NodeKubeletVersion(ctx context.Context, nodeName string) (string, error)
}

// Kube does the Kubernetes side of the rollout Cluster interface. The Kubernetes
// node name is the node's name.
type Kube struct {
	Ops KubeOps
	// Etcd asks each server's agent about its own member. Without it the health of
	// the members is unknown, and unknown counts as not healthy.
	Etcd EtcdProber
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
	return k.membersHealthy(ctx, servers, except)
}

// membersHealthy asks every server's own etcd member (except the one under
// change): each must be healthy, all must agree on the same member list, and that
// list must be exactly as long as the number of server nodes. A server that
// cannot be asked, or answers "unknown", is not healthy: with three servers one
// broken member leaves no room for taking a second one down.
func (k *Kube) membersHealthy(ctx context.Context, servers []k8s.ServerNode, except string) error {
	if k.Etcd == nil {
		return errors.New("etcd member health is unknown: no way to ask the servers")
	}
	var want map[string]bool
	own := map[string]bool{} // each asked server's own member
	asked := 0
	for _, s := range servers {
		if s.Name == except {
			continue
		}
		h, err := k.Etcd.EtcdHealth(ctx, s.Name)
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				return fmt.Errorf("the agent on %s is too old to report its etcd member: update its agent first", s.Name)
			}
			return fmt.Errorf("etcd of %s cannot be read: %w", s.Name, err)
		}
		if !h.GetApplicable() {
			if len(servers) == 1 {
				return nil // a single server with no etcd members: the API check is all there is
			}
			return fmt.Errorf("etcd of %s: %s", s.Name, h.GetReason())
		}
		if !h.GetHealthy() {
			return fmt.Errorf("etcd member of %s is not healthy: %s", s.Name, h.GetError())
		}
		got := map[string]bool{}
		for _, m := range h.GetMembers() {
			got[m.GetId()] = true
		}
		if h.GetMemberId() == "" || !got[h.GetMemberId()] {
			return fmt.Errorf("etcd of %s: its own member is not in the member list", s.Name)
		}
		if own[h.GetMemberId()] {
			return fmt.Errorf("etcd of %s: another server reports the same member", s.Name)
		}
		own[h.GetMemberId()] = true
		if want == nil {
			want = got
		} else if !sameSet(want, got) {
			return fmt.Errorf("the etcd members disagree about who is in the cluster (%s)", s.Name)
		}
		asked++
	}
	if asked == 0 {
		return nil // only the node under change is a server
	}
	if len(want) != len(servers) {
		return fmt.Errorf("etcd has %d members but Kubernetes has %d server nodes", len(want), len(servers))
	}
	// Every member must belong to a server: the asked ones are named above, the
	// rest can only be the node under change. A leftover member of a removed
	// server would otherwise hide behind an equal count.
	if left := len(want) - len(own); left != len(servers)-asked {
		return fmt.Errorf("etcd lists %d members that no asked server owns, expected %d: a leftover member of a removed server?", left, len(servers)-asked)
	}
	return nil
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
