package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// fakePartition is a node's data disk as far as partition changes go.
type fakePartition struct {
	serial   string
	refusals []string
	table    string // stands for the disk's partition table; changes when someone else changes the disk
	applied  *pb.PartitionRequest
	failWith error
	planned  *pb.PartitionRequest // what the last plan was asked, with the ids and the tick
}

func (p *fakePartition) digest(req *pb.PartitionRequest) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(p.serial+p.table+req.GetAction()+req.GetLabel()+strings.Join(p.refusals, "|"))))
}

func (f *fakeSystemAgent) PlanPartition(_ context.Context, _ *models.Node, req *pb.PartitionRequest) (*pb.PartitionPlan, error) {
	f.calls = append(f.calls, "planpartition "+req.Action)
	if f.err != nil {
		return nil, f.err
	}
	f.part.planned = req
	return &pb.PartitionPlan{Action: req.Action, Disk: req.Disk, Name: "sdb", DiskSizeBytes: 1000204886016, Model: "WD Blue", Serial: f.part.serial, Table: "gpt",
		Summary: "Rename /dev/sdb1", Before: `named "a"`, After: `named "b"`, Refusals: f.part.refusals, Digest: f.part.digest(req)}, nil
}

func (f *fakeSystemAgent) ApplyPartition(_ context.Context, _ *models.Node, req *pb.PartitionRequest) (*pb.PartitionResult, error) {
	f.calls = append(f.calls, "applypartition "+req.Action)
	if f.part.failWith != nil {
		return nil, f.part.failWith
	}
	f.part.applied = req
	return &pb.PartitionResult{Disk: req.Disk, Action: req.Action, Summary: "Rename /dev/sdb1", SavedTable: "/var/lib/pi-agent/partition-tables/sdb-1.sfdisk", Steps: []string{"saved"}}, nil
}

const partBody = `"action":"label","disk":"/dev/sdb","number":1,"label":"photos"`

func partPlan(t *testing.T, srv *Server) (digest string) {
	t.Helper()
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition/plan", "", `{`+partBody+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Digest string `json:"digest"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Digest
}

func TestAPartitionChangeNeedsTheTickTheSerialAndThePlanAndIsAudited(t *testing.T) {
	agent := &fakeSystemAgent{part: &fakePartition{serial: "WD-1234", table: "t1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := partPlan(t, srv)
	assert.Empty(t, agent.part.planned.Serial, "the plan is made from the ask alone")

	for name, extra := range map[string]string{
		"nothing":      ``,
		"no tick":      `,"serial":"WD-1234","plan_digest":"` + digest + `"`,
		"wrong serial": `,"ack":true,"serial":"WD-0000","plan_digest":"` + digest + `"`,
		"no digest":    `,"ack":true,"serial":"WD-1234"`,
		"old digest":   `,"ack":true,"serial":"WD-1234","plan_digest":"d-other"`,
	} {
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition", "", `{`+partBody+extra+`}`)
		assert.GreaterOrEqual(t, rec.Code, 400, name+": "+rec.Body.String())
		assert.Nil(t, agent.part.applied, name)
	}

	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition", "", `{`+partBody+`,"ack":true,"serial":"WD-1234","plan_digest":"`+digest+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, agent.part.applied)
	assert.Contains(t, rec.Body.String(), "partition-tables")

	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "disk", act.Area)
	assert.Equal(t, "partition-label", act.Action)
	assert.Equal(t, "/dev/sdb", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
	assert.Contains(t, act.Detail, "WD-1234")
	assert.Contains(t, act.Detail, "saved at", "the record says where the table as it was is kept")
}

func TestARefusedPartitionChangeNeverReachesTheNode(t *testing.T) {
	agent := &fakeSystemAgent{part: &fakePartition{serial: "WD-1234", table: "t1", refusals: []string{"this disk holds the node's system"}}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := partPlan(t, srv)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition", "", `{`+partBody+`,"ack":true,"serial":"WD-1234","plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "holds the node's system")
	for _, c := range agent.calls {
		assert.NotContains(t, c, "applypartition")
	}
}

func TestATableThatChangedAfterThePlanWasReadIsNotWritten(t *testing.T) {
	agent := &fakeSystemAgent{part: &fakePartition{serial: "WD-1234", table: "t1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := partPlan(t, srv)
	agent.part.table = "t2"
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition", "", `{`+partBody+`,"ack":true,"serial":"WD-1234","plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "read the plan again")
	assert.Nil(t, agent.part.applied)
}

func TestAFailedPartitionChangeIsAuditedAsFailed(t *testing.T) {
	agent := &fakeSystemAgent{part: &fakePartition{serial: "WD-1234", table: "t1", failWith: status.Error(codes.Internal, "the change did not work; the saved partition table was put back")}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := partPlan(t, srv)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/partition", "", `{`+partBody+`,"ack":true,"serial":"WD-1234","plan_digest":"`+digest+`"}`)
	assert.GreaterOrEqual(t, rec.Code, 400)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionFailed, act.Result)
	assert.Contains(t, act.Detail, "WD-1234")
}
