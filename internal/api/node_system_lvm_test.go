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

// fakeLvm is a node's LVM as far as changes go.
type fakeLvm struct {
	refusals []string
	state    string // changes when someone else changes LVM
	applied  *pb.LvmRequest
}

func (l *fakeLvm) digest(req *pb.LvmRequest) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(l.state+req.GetAction()+req.GetVg()+req.GetLv()+strings.Join(l.refusals, "|"))))
}

func (f *fakeSystemAgent) PlanLvm(_ context.Context, _ *models.Node, req *pb.LvmRequest) (*pb.LvmPlan, error) {
	f.calls = append(f.calls, "planlvm "+req.Action)
	return &pb.LvmPlan{Action: req.Action, Vg: req.Vg, Lv: req.Lv, Summary: "Make volume group " + req.Vg, Refusals: f.lvm.refusals, Digest: f.lvm.digest(req), NeedsAck: true}, nil
}

func (f *fakeSystemAgent) ApplyLvm(_ context.Context, _ *models.Node, req *pb.LvmRequest) (*pb.LvmResult, error) {
	f.calls = append(f.calls, "applylvm "+req.Action)
	f.lvm.applied = req
	return &pb.LvmResult{Action: req.Action, Vg: req.Vg, Summary: "Make volume group " + req.Vg, Steps: []string{"pvcreate"}}, nil
}

const lvmBody = `"action":"createvg","vg":"newvg","devices":["/dev/sdb1"]`

func lvmPlan(t *testing.T, srv *Server) string {
	t.Helper()
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/lvm/plan", "", `{`+lvmBody+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Digest string `json:"digest"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Digest
}

func TestAnLvmChangeNeedsTheTickAndThePlanAndIsAudited(t *testing.T) {
	agent := &fakeSystemAgent{lvm: &fakeLvm{state: "s1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := lvmPlan(t, srv)
	for name, extra := range map[string]string{
		"nothing":    ``,
		"no tick":    `,"plan_digest":"` + digest + `"`,
		"no digest":  `,"ack":true`,
		"old digest": `,"ack":true,"plan_digest":"d-other"`,
	} {
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/lvm", "", `{`+lvmBody+extra+`}`)
		assert.GreaterOrEqual(t, rec.Code, 400, name+": "+rec.Body.String())
		assert.Nil(t, agent.lvm.applied, name)
	}
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/lvm", "", `{`+lvmBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, agent.lvm.applied)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "disk", act.Area)
	assert.Equal(t, "lvm-createvg", act.Action)
	assert.Equal(t, "newvg", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
}

func TestARefusedLvmChangeOrAChangedNodeNeverReachesTheApply(t *testing.T) {
	agent := &fakeSystemAgent{lvm: &fakeLvm{state: "s1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := lvmPlan(t, srv)
	agent.lvm.state = "s2"
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/lvm", "", `{`+lvmBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "read the plan again")
	agent.lvm.refusals = []string{"the group holds the root file system"}
	digest = lvmPlan(t, srv)
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/lvm", "", `{`+lvmBody+`,"ack":true,"plan_digest":"`+digest+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "root file system")
	assert.Nil(t, agent.lvm.applied)
}
