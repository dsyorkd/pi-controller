package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// RolloutAgent is everything a rollout asks of a node's agent. *agentclient.Client satisfies it.
type RolloutAgent interface {
	adapters.PackageAgent
	adapters.K3sAgent
	adapters.PowerAgent
	adapters.RestoreAgent
	EtcdHealth(ctx context.Context, node *models.Node) (*pb.EtcdHealth, error)
}

// etcdByName lets the Kubernetes adapter ask an agent about a node it only knows by name.
type etcdByName struct {
	db    *storage.Database
	agent RolloutAgent
}

func (e etcdByName) EtcdHealth(ctx context.Context, node string) (*pb.EtcdHealth, error) {
	n, err := nodeByName(e.db, node)
	if err != nil {
		return nil, err
	}
	return e.agent.EtcdHealth(ctx, n)
}

func nodeByName(db *storage.Database, name string) (*models.Node, error) {
	var n models.Node
	if err := db.DB().Where("name = ?", name).Take(&n).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: node %q", ErrNotFound, name)
		}
		return nil, err
	}
	return &n, nil
}

// RolloutEngineDeps is what the engines of a rollout are built from.
type RolloutEngineDeps struct {
	DB    *storage.Database
	Agent RolloutAgent
	Kube  KubeOpsFactory // nil uses the real Kubernetes API
	Maint rollout.Maintenance
	Store rollout.Store
	// Poll shortens the waits (tests only).
	Poll time.Duration
}

// NewRolloutEngineBuilder returns the function the manager builds each rollout's
// engine with. The Kubernetes adapter marks the nodes it cordons with the rollout's
// id, so every rollout has its own. It refuses to build when something the rollout
// needs is missing, before any rollout is saved.
func NewRolloutEngineBuilder(d RolloutEngineDeps) func(*rollout.Rollout) (*rollout.Engine, error) {
	return func(r *rollout.Rollout) (*rollout.Engine, error) {
		if d.Agent == nil || d.Maint == nil || d.Store == nil {
			return nil, fmt.Errorf("%w: updates are not set up on this controller", ErrInvalidInput)
		}
		var c models.Cluster
		if err := d.DB.DB().Where("name = ?", r.Cluster).Take(&c).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("%w: cluster %q", ErrNotFound, r.Cluster)
			}
			return nil, err
		}
		factory := d.Kube
		if factory == nil {
			factory = DefaultKubeOpsFactory
		}
		kube, err := clusterKube(d.DB, factory, &c)
		if err != nil {
			return nil, err
		}
		netboot := map[string]bool{}
		for _, n := range r.Settings.AllowNetboot {
			netboot[n] = true
		}
		pkgs := &adapters.Packages{
			Agent:        d.Agent,
			Resolve:      func(name string) (*models.Node, error) { return nodeByName(d.DB, name) },
			AllowNetboot: func(node string) bool { return netboot[node] },
			Names:        stepPackageNames(r),
			Poll:         d.Poll,
			K3s:          d.Agent,
			TargetK3s:    r.Settings.TargetK3s,
			NodeVersion:  kube.NodeKubeletVersion,
		}
		if err := pkgs.Validate(); err != nil {
			return nil, err
		}
		power := &adapters.Power{Agent: d.Agent, Resolve: pkgs.Resolve, Poll: d.Poll, AllowNetboot: pkgs.AllowNetboot}
		return &rollout.Engine{
			Cluster: &adapters.Kube{Ops: kube, Etcd: etcdByName{db: d.DB, agent: d.Agent}, Owner: r.ID, Poll: d.Poll},
			Node:    adapters.Machine{Packages: pkgs, Power: power},
			Maint:   d.Maint,
			Store:   d.Store,

			AutoRollbackFailing: r.Settings.AutoRollbackFailing,
			Soak:                time.Duration(r.Settings.SoakSeconds) * time.Second,
		}, nil
	}
}

// stepPackageNames gives the packages each node's step is limited to (a security-only
// step); a node without any is upgraded as a whole.
func stepPackageNames(r *rollout.Rollout) func(node string) []string {
	names := map[string][]string{}
	for i := range r.Nodes {
		if len(r.Nodes[i].Step.PackageNames) > 0 {
			names[r.Nodes[i].Step.Node] = r.Nodes[i].Step.PackageNames
		}
	}
	return func(node string) []string { return names[node] }
}
