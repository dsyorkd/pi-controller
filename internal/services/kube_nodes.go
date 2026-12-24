package services

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// KubeNodeManager changes a cluster's nodes through its Kubernetes API.
// *k8s.Client satisfies it.
type KubeNodeManager interface {
	DrainNode(ctx context.Context, nodeName string) error
	DeleteNode(ctx context.Context, nodeName string) error
	// NodeNotReady reports whether Kubernetes sees the node as not serving.
	NodeNotReady(ctx context.Context, nodeName string) (bool, error)
	// ServerNodes lists the control plane and etcd nodes Kubernetes has.
	ListServerNodes(ctx context.Context) ([]k8s.ServerNode, error)
	// NodeExists reports whether the Node object is still there.
	NodeExists(ctx context.Context, nodeName string) (bool, error)
	EnsurePiNodeCRD(ctx context.Context) error
	SyncPiNode(ctx context.Context, state k8s.PiNodeState) error
	DeletePiNode(ctx context.Context, nodeName string) error
}

// KubeNodeFactory builds a KubeNodeManager from a kubeconfig.
type KubeNodeFactory func(kubeconfig []byte) (KubeNodeManager, error)

// DefaultKubeNodeFactory connects to the real Kubernetes API.
func DefaultKubeNodeFactory(kubeconfig []byte) (KubeNodeManager, error) {
	l := logrus.New()
	l.SetLevel(logrus.WarnLevel)
	return k8s.NewClientFromKubeconfig(kubeconfig, l)
}

// withKube runs fn against the cluster's Kubernetes API. The stored kubeconfig
// points at the first server; in an HA cluster the other servers serve the same
// API, so when the first cannot be reached the others are tried. An error the
// API itself returned is final.
func withKube(db *storage.Database, factory KubeNodeFactory, c *models.Cluster, fn func(KubeNodeManager) error) error {
	if factory == nil {
		return fmt.Errorf("%w: no Kubernetes connection is configured", ErrClusterUnreachable)
	}
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil || len(raw) == 0 {
		return fmt.Errorf("%w: cluster %q has no usable kubeconfig", ErrClusterUnreachable, c.Name)
	}
	attempts := [][]byte{raw}
	for _, endpoint := range otherServerEndpoints(db, c) {
		attempts = append(attempts, []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint)))
	}
	var last error
	for _, kc := range attempts {
		mgr, err := factory(kc)
		if err == nil {
			err = fn(mgr)
		}
		if err == nil {
			return nil
		}
		if _, _, isAPI := k8s.IsAPIError(err); isAPI {
			return err
		}
		last = err
	}
	return fmt.Errorf("%w: %v", ErrClusterUnreachable, last)
}
