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

// fakeFormat is a node's one data disk: what it says about itself, and what was asked of it.
type fakeFormat struct {
	serial   string
	refusals []string
	contents []string
	applied  *pb.FormatRequest
	failWith error
}

func (f *fakeFormat) digest() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(f.serial+strings.Join(f.refusals, "|")+strings.Join(f.contents, "|"))))
}

func (f *fakeSystemAgent) PlanFormat(_ context.Context, _ *models.Node, req *pb.FormatRequest) (*pb.FormatPlan, error) {
	f.calls = append(f.calls, "planformat "+req.Device)
	if f.err != nil {
		return nil, f.err
	}
	d := f.format
	return &pb.FormatPlan{Device: req.Device, Name: strings.TrimPrefix(req.Device, "/dev/"), Type: "disk", SizeBytes: 1000204886016, Model: "WD Blue", Serial: d.serial,
		Contents: d.contents, Refusals: d.refusals, Fstype: req.Fstype, Label: req.Label, AvailableFstypes: []string{"ext4", "xfs"}, Digest: d.digest()}, nil
}

func (f *fakeSystemAgent) ApplyFormat(_ context.Context, _ *models.Node, req *pb.FormatRequest) (*pb.FormatResult, error) {
	f.calls = append(f.calls, "applyformat "+req.Device)
	if f.format.failWith != nil {
		return nil, f.format.failWith
	}
	f.format.applied = req
	return &pb.FormatResult{Device: req.Device, Fstype: req.Fstype, Label: req.Label, Uuid: "new-uuid", Steps: []string{"wipefs", "mkfs"}}, nil
}

func formatBody(extra string) string {
	return `{"device":"/dev/sdb","fstype":"ext4","label":"data"` + extra + `}`
}

func formatPlanDigest(t *testing.T, srv *Server) string {
	t.Helper()
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format/plan", "", formatBody(""))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Digest string `json:"digest"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Digest
}

func TestAFormatNeedsTheNameTheSerialAndThePlanAndIsAuditedWithWhatWasOnTheDisk(t *testing.T) {
	agent := &fakeSystemAgent{format: &fakeFormat{serial: "WD-1234", contents: []string{`sdb1, ext4 "photos"`}}}
	srv, db := systemServer(t, agent)
	addNode(t, db)

	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format/plan", "", formatBody(""))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "WD-1234")
	assert.Contains(t, rec.Body.String(), "photos")
	digest := formatPlanDigest(t, srv)

	for name, extra := range map[string]string{
		"nothing":      ``,
		"wrong name":   `,"confirm_name":"sdc","serial":"WD-1234","plan_digest":"` + digest + `"`,
		"wrong serial": `,"confirm_name":"sdb","serial":"WD-0000","plan_digest":"` + digest + `"`,
		"no digest":    `,"confirm_name":"sdb","serial":"WD-1234"`,
		"old digest":   `,"confirm_name":"sdb","serial":"WD-1234","plan_digest":"d-other"`,
	} {
		rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format", "", formatBody(extra))
		assert.GreaterOrEqual(t, rec.Code, 400, name+": "+rec.Body.String())
		assert.Nil(t, agent.format.applied, name)
	}

	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format", "", formatBody(`,"confirm_name":"sdb","serial":"WD-1234","plan_digest":"`+digest+`"`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, agent.format.applied)
	assert.Equal(t, "new-uuid", func() string {
		var o struct {
			UUID string `json:"uuid"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &o)
		return o.UUID
	}())

	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "disk", act.Area)
	assert.Equal(t, "format", act.Action)
	assert.Equal(t, "/dev/sdb", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
	assert.Contains(t, act.Detail, "WD-1234")
	assert.Contains(t, act.Detail, "photos", "the record says what was destroyed")
}

func TestARefusedDiskNeverReachesTheNode(t *testing.T) {
	agent := &fakeSystemAgent{format: &fakeFormat{serial: "WD-1234", refusals: []string{"sdb1 holds system or boot files (it is mounted at /boot/firmware)"}}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := formatPlanDigest(t, srv)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format", "", formatBody(`,"confirm_name":"sdb","serial":"WD-1234","plan_digest":"`+digest+`"`))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "boot files")
	assert.Nil(t, agent.format.applied)
	for _, c := range agent.calls {
		assert.NotContains(t, c, "applyformat")
	}
}

func TestADiskThatChangedAfterThePlanWasReadIsNotFormatted(t *testing.T) {
	agent := &fakeSystemAgent{format: &fakeFormat{serial: "WD-1234"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := formatPlanDigest(t, srv)
	agent.format.contents = []string{"a new partition"}
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format", "", formatBody(`,"confirm_name":"sdb","serial":"WD-1234","plan_digest":"`+digest+`"`))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "read the plan again")
	assert.Nil(t, agent.format.applied)
}

func TestAFailedFormatIsAuditedAsFailedWithWhatItWasAbout(t *testing.T) {
	agent := &fakeSystemAgent{format: &fakeFormat{serial: "WD-1234", contents: []string{"sdb1"}, failWith: status.Error(codes.Internal, "mkfs.ext4 failed (boom). The disk may be half erased")}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	digest := formatPlanDigest(t, srv)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/disks/format", "", formatBody(`,"confirm_name":"sdb","serial":"WD-1234","plan_digest":"`+digest+`"`))
	assert.GreaterOrEqual(t, rec.Code, 400)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionFailed, act.Result)
	assert.Contains(t, act.Detail, "WD-1234")
}
