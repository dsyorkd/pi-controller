package adapters

import (
	"context"
	"errors"
	"fmt"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// RestoreAgent is the part of the agent client the datastore steps need. *agentclient.Client satisfies it.
type RestoreAgent interface {
	RestoreK3sDatastore(ctx context.Context, node *models.Node, restoreID, step string) (*pb.RestoreK3SDatastoreResponse, error)
}

// Datastore runs the datastore steps of a cluster-wide rollback on the node's agent.
type Datastore struct {
	Agent   RestoreAgent
	Resolve func(name string) (*models.Node, error)
}

var _ rollout.Datastore = (*Datastore)(nil)

// Step runs one step (check, stop, move_aside, restore, start or cancel) of the restore point restoreID on the node.
func (d *Datastore) Step(ctx context.Context, node, restoreID, step string) (rollout.DatastoreInfo, error) {
	if d.Agent == nil || d.Resolve == nil {
		return rollout.DatastoreInfo{}, errors.New("no way to reach the node's agent")
	}
	n, err := d.Resolve(node)
	if err != nil {
		return rollout.DatastoreInfo{}, fmt.Errorf("find node %s: %w", node, err)
	}
	resp, err := d.Agent.RestoreK3sDatastore(ctx, n, restoreID, step)
	if err != nil {
		return rollout.DatastoreInfo{}, err
	}
	return rollout.DatastoreInfo{Version: resp.GetVersion(), Snapshot: resp.GetSnapshot(), SnapshotUnix: resp.GetSnapshotUnix()}, nil
}
