package adapters

import (
	"context"
	"errors"
	"testing"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type restoreAgentFake struct {
	node     string
	id, step string
	resp     *pb.RestoreK3SDatastoreResponse
	err      error
}

func (f *restoreAgentFake) RestoreK3sDatastore(_ context.Context, n *models.Node, id, step string) (*pb.RestoreK3SDatastoreResponse, error) {
	f.node, f.id, f.step = n.Name, id, step
	return f.resp, f.err
}

func TestDatastoreStepAsksTheNodesAgent(t *testing.T) {
	f := &restoreAgentFake{resp: &pb.RestoreK3SDatastoreResponse{Version: "v1.34.1+k3s1", Snapshot: "snap", SnapshotUnix: 42}}
	d := &Datastore{Agent: f, Resolve: func(n string) (*models.Node, error) { return &models.Node{Name: n}, nil }}
	info, err := d.Step(context.Background(), "s1", "r1", "check")
	if err != nil || info.Version != "v1.34.1+k3s1" || info.Snapshot != "snap" || info.SnapshotUnix != 42 {
		t.Fatalf("info %+v err %v", info, err)
	}
	if f.node != "s1" || f.id != "r1" || f.step != "check" {
		t.Fatalf("asked %+v", f)
	}
	f.err = errors.New("no")
	if _, err := d.Step(context.Background(), "s1", "r1", "stop"); err == nil {
		t.Fatal("an agent error was lost")
	}
	d.Resolve = func(string) (*models.Node, error) { return nil, errors.New("unknown") }
	if _, err := d.Step(context.Background(), "s9", "r1", "stop"); err == nil {
		t.Fatal("an unknown node was accepted")
	}
	if _, err := (&Datastore{}).Step(context.Background(), "s1", "r1", "stop"); err == nil {
		t.Fatal("no agent was accepted")
	}
}
