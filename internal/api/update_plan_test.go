package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeUpdateAgent struct {
	down map[string]bool
}

func (f *fakeUpdateAgent) SystemInventory(_ context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if f.down[n.Name] {
		return nil, errors.New("connection refused")
	}
	return &pb.GetSystemInventoryResponse{PackageManager: "apt", Architecture: "arm64",
		Updates: []*pb.PackageUpdateInfo{{Name: "curl", CurrentVersion: "1", NewVersion: "2"}}}, nil
}

func (f *fakeUpdateAgent) PreviewPackageJob(context.Context, *models.Node, string, []string) (*pb.PackagePreview, error) {
	return &pb.PackagePreview{Simulated: true}, nil
}

func (f *fakeUpdateAgent) PackageVersions(context.Context, *models.Node, []string) (*pb.PackageVersionsResponse, error) {
	return &pb.PackageVersionsResponse{RestoreSupported: true, Packages: []*pb.PackageVersionInfo{{Name: "curl", InstalledVersion: "1", CandidateVersion: "2"}}}, nil
}

func (f *fakeUpdateAgent) EtcdHealth(context.Context, *models.Node) (*pb.EtcdHealth, error) {
	return &pb.EtcdHealth{Applicable: true, Healthy: true}, nil
}

type fakeKubeState struct{ states map[string]k8s.NodeState }

func (f fakeKubeState) NodeStates(context.Context) (map[string]k8s.NodeState, error) {
	return f.states, nil
}

func updateServer(t *testing.T, agent *fakeUpdateAgent, kube services.KubeStateFactory) (*Server, uint) {
	t.Helper()
	srv, db := systemServerWith(t, nil, WithUpdateAgent(agent, kube))
	c := &models.Cluster{Name: "home", Status: models.ClusterStatusActive, HA: true,
		KubeConfig: base64.StdEncoding.EncodeToString([]byte("apiVersion: v1"))}
	require.NoError(t, db.DB().Create(c).Error)
	for i, n := range []struct {
		name string
		role models.NodeRole
	}{{"s1", models.NodeRoleMaster}, {"s2", models.NodeRoleMaster}, {"s3", models.NodeRoleMaster}, {"w1", models.NodeRoleWorker}} {
		require.NoError(t, db.DB().Create(&models.Node{Name: n.name, IPAddress: "10.1.0." + string(rune('1'+i)), MACAddress: "02:00:00:00:01:0" + string(rune('1'+i)),
			Role: n.role, ClusterID: &c.ID, Status: models.NodeStatusReady}).Error)
	}
	return srv, c.ID
}

func allReady() services.KubeStateFactory {
	st := map[string]k8s.NodeState{}
	for _, n := range []string{"s1", "s2", "s3", "w1"} {
		st[n] = k8s.NodeState{Ready: true, KubeletVersion: "v1.34.12+k3s1"}
	}
	return func([]byte) (services.KubeStateReader, error) { return fakeKubeState{st}, nil }
}

func TestUpdatePlanRoute(t *testing.T) {
	srv, _ := updateServer(t, &fakeUpdateAgent{}, allReady())
	rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", map[string]any{"cluster": "home", "scope": "all"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out services.UpdatePlanView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Len(t, out.Facts, 4)
	require.NotEmpty(t, out.Plan.Batches)
	var order []string
	for _, b := range out.Plan.Batches {
		for _, s := range b.Steps {
			order = append(order, s.Node)
			assert.True(t, s.Packages)
		}
	}
	assert.Equal(t, "w1", order[0], "package-only plans put workers first")
	assert.Len(t, order, 4)
	assert.Equal(t, "v1.34.12+k3s1", out.Facts[0].K3sVersion)

	// the same JSON uses snake_case names a page can rely on
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Contains(t, raw, "plan")
	assert.Contains(t, raw["facts"].([]any)[0], "restore_point_ok")
}

func TestUpdatePlanHoldsANodeItCannotRead(t *testing.T) {
	srv, _ := updateServer(t, &fakeUpdateAgent{down: map[string]bool{"w1": true}}, allReady())
	rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", map[string]any{"cluster": "home", "scope": "all"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out services.UpdatePlanView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	for _, b := range out.Plan.Batches {
		for _, s := range b.Steps {
			assert.NotEqual(t, "w1", s.Node, "an unreadable node is not planned")
		}
	}
	assert.Contains(t, rec.Body.String(), "w1")
}

func TestUpdatePlanRouteRefusals(t *testing.T) {
	srv, _ := updateServer(t, &fakeUpdateAgent{}, allReady())
	for name, body := range map[string]map[string]any{
		"no cluster":      {},
		"bad scope":       {"cluster": "home", "scope": "everything"},
		"bad parallelism": {"cluster": "home", "max_unavailable": 0},
		"bad soak":        {"cluster": "home", "soak_seconds": 99999},
	} {
		rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name+": "+rec.Body.String())
	}
	rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", map[string]any{"cluster": "ghost"})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestUpdatePlanRouteWithoutAnAgentIsNotImplemented(t *testing.T) {
	srv, _ := systemServerWith(t, nil)
	rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", map[string]any{"cluster": "home"})
	assert.Equal(t, http.StatusNotImplemented, rec.Code, rec.Body.String())
}

func TestUpdatePlanWhenKubernetesCannotBeReadNothingIsPlanned(t *testing.T) {
	down := func([]byte) (services.KubeStateReader, error) { return nil, errors.New("no route to host") }
	srv, _ := updateServer(t, &fakeUpdateAgent{}, down)
	rec := agentCall(srv, "POST", "/api/v1/updates/plan", "", "", map[string]any{"cluster": "home", "scope": "all"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out services.UpdatePlanView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Empty(t, out.Plan.Batches)
	assert.Contains(t, rec.Body.String(), "Kubernetes could not be read")
}
