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

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// fakeRaid is a node's RAID as far as changes go.
type fakeRaid struct {
	refusals []string
	state    string // changes when someone else changes the arrays
	applied  *pb.RaidRequest
}

func (r *fakeRaid) digest(req *pb.RaidRequest) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(r.state+req.GetAction()+req.GetArray()+strings.Join(r.refusals, "|"))))
}

func (f *fakeSystemAgent) PlanRaid(_ context.Context, _ *models.Node, req *pb.RaidRequest) (*pb.RaidPlan, error) {
	f.calls = append(f.calls, "planraid "+req.Action)
	return &pb.RaidPlan{Action: req.Action, Array: req.Array, Summary: "Stop the array " + req.Array, Refusals: f.raid.refusals, Digest: f.raid.digest(req)}, nil
}

func (f *fakeSystemAgent) ApplyRaid(_ context.Context, _ *models.Node, req *pb.RaidRequest) (*pb.RaidResult, error) {
	f.calls = append(f.calls, "applyraid "+req.Action)
	f.raid.applied = req
	return &pb.RaidResult{Action: req.Action, Array: req.Array, Summary: "Stop the array " + req.Array, Steps: []string{"mdadm --stop"}}, nil
}

const raidBody = `"action":"stop","array":"md0"`

func raidPlan(t *testing.T, srv *Server) string {
	t.Helper()
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid/plan", "", `{`+raidBody+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Digest string `json:"digest"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Digest
}

func TestARaidChangeNeedsTheTickAndThePlanAndIsAudited(t *testing.T) {
	agent := &fakeSystemAgent{raid: &fakeRaid{state: "s1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := raidPlan(t, srv)
	for name, extra := range map[string]string{
		"nothing":    ``,
		"no tick":    `,"plan_digest":"` + digest + `"`,
		"no digest":  `,"ack":true`,
		"old digest": `,"ack":true,"plan_digest":"d-other"`,
	} {
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid", "", `{`+raidBody+extra+`}`)
		assert.GreaterOrEqual(t, rec.Code, 400, name+": "+rec.Body.String())
		assert.Nil(t, agent.raid.applied, name)
	}
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid", "", `{`+raidBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, agent.raid.applied)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "raid-stop", act.Action)
	assert.Equal(t, "md0", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
}

func TestARefusedRaidChangeOrAChangedNodeNeverReachesTheApply(t *testing.T) {
	agent := &fakeSystemAgent{raid: &fakeRaid{state: "s1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := raidPlan(t, srv)
	agent.raid.state = "s2"
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid", "", `{`+raidBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	agent.raid.refusals = []string{"md0 is mounted at /data"}
	digest = raidPlan(t, srv)
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid", "", `{`+raidBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "mounted at /data")
	assert.Nil(t, agent.raid.applied)
}

func TestAReplaceCarriesBothDevicesToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{raid: &fakeRaid{state: "s1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `"action":"replace","array":"md0","device":"/dev/sdd1","new_device":"/dev/sdb2"`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid/plan", "", `{`+body+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var plan struct{ Digest string }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/raid", "", `{`+body+`,"ack":true,"plan_digest":"`+plan.Digest+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, agent.raid.applied)
	assert.Equal(t, "/dev/sdd1", agent.raid.applied.GetDevice())
	assert.Equal(t, "/dev/sdb2", agent.raid.applied.GetNewDevice())
}
