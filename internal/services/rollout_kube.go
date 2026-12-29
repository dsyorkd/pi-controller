package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// KubeOpsFactory builds the rollout's Kubernetes calls from a kubeconfig.
type KubeOpsFactory func(kubeconfig []byte) (adapters.KubeOps, error)

// DefaultKubeOpsFactory connects to the real Kubernetes API.
func DefaultKubeOpsFactory(kubeconfig []byte) (adapters.KubeOps, error) {
	l := logrus.New()
	l.SetLevel(logrus.WarnLevel)
	return k8s.NewClientFromKubeconfig(kubeconfig, l)
}

// failoverKube tries each of the cluster's servers in turn. A rollout takes servers
// down one after another, and the stored kubeconfig points at the first one, so a
// single connection would fail exactly when its server is being updated. An answer
// from the API itself (even an error) is final; only a failure to reach a server
// moves on to the next.
type failoverKube struct{ clients []adapters.KubeOps }

func (f *failoverKube) try(fn func(adapters.KubeOps) error) error {
	var last error
	for _, c := range f.clients {
		err := fn(c)
		if err == nil {
			return nil
		}
		if _, _, isAPI := k8s.IsAPIError(err); isAPI {
			return err
		}
		last = err
	}
	if last == nil {
		last = errors.New("no Kubernetes connection")
	}
	return last
}

func (f *failoverKube) CordonForRollout(ctx context.Context, node, owner string) error {
	return f.try(func(c adapters.KubeOps) error { return c.CordonForRollout(ctx, node, owner) })
}

func (f *failoverKube) UncordonForRollout(ctx context.Context, node, owner string) error {
	return f.try(func(c adapters.KubeOps) error { return c.UncordonForRollout(ctx, node, owner) })
}

func (f *failoverKube) EtcdHealthy(ctx context.Context) error {
	return f.try(func(c adapters.KubeOps) error { return c.EtcdHealthy(ctx) })
}

func (f *failoverKube) DrainNode(ctx context.Context, node string) error {
	return f.try(func(c adapters.KubeOps) error { return c.DrainNode(ctx, node) })
}

func (f *failoverKube) NodeNotReady(ctx context.Context, node string) (not bool, err error) {
	err = f.try(func(c adapters.KubeOps) (e error) { not, e = c.NodeNotReady(ctx, node); return })
	return
}

func (f *failoverKube) ListServerNodes(ctx context.Context) (out []k8s.ServerNode, err error) {
	err = f.try(func(c adapters.KubeOps) (e error) { out, e = c.ListServerNodes(ctx); return })
	return
}

func (f *failoverKube) NodeKubeletVersion(ctx context.Context, node string) (v string, err error) {
	err = f.try(func(c adapters.KubeOps) (e error) { v, e = c.NodeKubeletVersion(ctx, node); return })
	return
}

// clusterKube builds the failover calls for a cluster: its stored kubeconfig first,
// then the same one pointed at each of the other servers.
func clusterKube(db *storage.Database, factory KubeOpsFactory, c *models.Cluster) (*failoverKube, error) {
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("%w: cluster %q has no usable kubeconfig", ErrClusterUnreachable, c.Name)
	}
	attempts := [][]byte{raw}
	for _, endpoint := range otherServerEndpoints(db, c) {
		attempts = append(attempts, []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint)))
	}
	f := &failoverKube{}
	var last error
	for _, kc := range attempts {
		ops, err := factory(kc)
		if err != nil {
			last = err
			continue
		}
		f.clients = append(f.clients, ops)
	}
	if len(f.clients) == 0 {
		return nil, fmt.Errorf("%w: %v", ErrClusterUnreachable, last)
	}
	return f, nil
}
