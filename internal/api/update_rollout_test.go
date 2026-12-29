package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// rolloutFakeAgent does everything a rollout asks of an agent, successfully.
type rolloutFakeAgent struct {
	fakeUpdateAgent
	unpinned []string

	// the datastore steps of a cluster-wide rollback: the steps asked for ("step node"), and a step that waits for hold to close
	dsMu      sync.Mutex
	dsSteps   []string
	dsHold    string // "step" that waits
	dsRelease chan struct{}
	dsSnap    int64
}

func (a *rolloutFakeAgent) RestoreK3sDatastore(ctx context.Context, n *models.Node, _, step string) (*pb.RestoreK3SDatastoreResponse, error) {
	a.dsMu.Lock()
	a.dsSteps = append(a.dsSteps, step+" "+n.Name)
	hold, release, snap := a.dsHold, a.dsRelease, a.dsSnap
	a.dsMu.Unlock()
	if step == hold && release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &pb.RestoreK3SDatastoreResponse{Version: "v1.34.12+k3s1", Snapshot: "snap", SnapshotUnix: snap}, nil
}

func (a *rolloutFakeAgent) dsLog() []string {
	a.dsMu.Lock()
	defer a.dsMu.Unlock()
	return append([]string(nil), a.dsSteps...)
}

func (a *rolloutFakeAgent) SaveRestorePoint(context.Context, *models.Node, []string) (*pb.RestorePoint, error) {
	return &pb.RestorePoint{Ref: "rp-1", Supported: true}, nil
}
func (a *rolloutFakeAgent) StartPackageJob(context.Context, *models.Node, string, []string, bool) (string, error) {
	return "job-1", nil
}
func (a *rolloutFakeAgent) StartPackageRestore(context.Context, *models.Node, string, []string) (string, error) {
	return "job-2", nil
}
func (a *rolloutFakeAgent) PreviewPackageRestore(context.Context, *models.Node, string, []string) (*pb.PackagePreview, error) {
	return &pb.PackagePreview{}, nil
}
func (a *rolloutFakeAgent) PackageJob(context.Context, *models.Node, string, int) (*pb.PackageJobStatus, error) {
	return &pb.PackageJobStatus{State: "succeeded"}, nil
}
func (a *rolloutFakeAgent) PinRestorePoint(context.Context, *models.Node, string, string) (*pb.RestorePoint, error) {
	return &pb.RestorePoint{}, nil
}
func (a *rolloutFakeAgent) SaveK3sRestorePoint(context.Context, *models.Node, string) (*pb.K3SRestorePoint, error) {
	return &pb.K3SRestorePoint{}, nil
}
func (a *rolloutFakeAgent) UpgradeK3s(context.Context, *models.Node, string) error  { return nil }
func (a *rolloutFakeAgent) RollbackK3s(context.Context, *models.Node, string) error { return nil }
func (a *rolloutFakeAgent) PinK3sRestorePoint(context.Context, *models.Node, string, string) error {
	return nil
}
func (a *rolloutFakeAgent) UnpinK3sRestorePoint(_ context.Context, n *models.Node, id string) error {
	a.unpinned = append(a.unpinned, n.Name+"/"+id)
	return nil
}
func (a *rolloutFakeAgent) PlanPower(context.Context, *models.Node, *pb.PowerRequest) (*pb.PowerPlan, error) {
	return &pb.PowerPlan{BootId: "b1"}, nil
}
func (a *rolloutFakeAgent) ApplyPower(context.Context, *models.Node, *pb.PowerRequest) (*pb.PowerStatus, error) {
	return &pb.PowerStatus{BootId: "b1"}, nil
}

// EtcdHealth reports a one-member cluster: the one server knows only itself.
func (a *rolloutFakeAgent) EtcdHealth(context.Context, *models.Node) (*pb.EtcdHealth, error) {
	return &pb.EtcdHealth{Applicable: true, Healthy: true, MemberId: "m1", Members: []*pb.EtcdMember{{Id: "m1", Name: "s1"}}}, nil
}

type rolloutFakeKube struct{}

func (rolloutFakeKube) CordonForRollout(context.Context, string, string) error   { return nil }
func (rolloutFakeKube) UncordonForRollout(context.Context, string, string) error { return nil }
func (rolloutFakeKube) EtcdHealthy(context.Context) error                        { return nil }
func (rolloutFakeKube) DrainNode(context.Context, string) error                  { return nil }
func (rolloutFakeKube) NodeNotReady(context.Context, string) (bool, error)       { return false, nil }
func (rolloutFakeKube) NodeKubeletVersion(context.Context, string) (string, error) {
	return "v1.34.12+k3s1", nil
}
func (rolloutFakeKube) ListServerNodes(context.Context) ([]k8s.ServerNode, error) {
	return []k8s.ServerNode{{Name: "s1", Ready: true}}, nil
}

func rolloutServer(t *testing.T, seed func(db *storage.Database)) (*Server, *storage.Database, *rolloutFakeAgent) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	c := &models.Cluster{Name: "home", Status: models.ClusterStatusActive, KubeConfig: base64.StdEncoding.EncodeToString([]byte("apiVersion: v1"))}
	require.NoError(t, db.DB().Create(c).Error)
	for i, n := range []struct {
		name string
		role models.NodeRole
	}{{"s1", models.NodeRoleMaster}, {"w1", models.NodeRoleWorker}, {"w2", models.NodeRoleWorker}} {
		require.NoError(t, db.DB().Create(&models.Node{Name: n.name, IPAddress: "10.3.0." + string(rune('1'+i)), MACAddress: "02:00:00:00:03:0" + string(rune('1'+i)),
			Role: n.role, ClusterID: &c.ID, Status: models.NodeStatusReady}).Error)
	}
	if seed != nil {
		seed(db)
	}
	agent := &rolloutFakeAgent{}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db,
		WithK3sAgent(idleAgent{}), WithKubeNodes(func([]byte) (services.KubeNodeManager, error) { return noKube{}, nil }),
		WithUpdateAgent(agent, readyNodes("s1", "w1", "w2")),
		WithRolloutAgent(agent, func([]byte) (adapters.KubeOps, error) { return rolloutFakeKube{}, nil }))
	t.Cleanup(srv.agentWatcher.Close)
	t.Cleanup(func() { srv.updates.Close() })
	return srv, db, agent
}

func TestRolloutRoutesStartRunAndReport(t *testing.T) {
	srv, db, _ := rolloutServer(t, nil)
	rec := agentCall(srv, "GET", "/api/v1/updates/rollouts", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"rollouts":[]`)

	rec = agentCall(srv, "POST", "/api/v1/updates/rollouts", "", "", map[string]any{"cluster": "home", "scope": "all", "allow_low_quorum": true, "confirmed_api_host": true, "soak_seconds": 0})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var started rollout.Rollout
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &started))
	assert.Regexp(t, `^ro-[0-9a-f]{16}$`, started.ID)

	require.Eventually(t, func() bool {
		rec := agentCall(srv, "GET", "/api/v1/updates/rollouts/"+started.ID, "", "", nil)
		var r rollout.Rollout
		return rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &r) == nil && r.Status == rollout.StatusDone
	}, 40*time.Second, 50*time.Millisecond, "the rollout should run to the end against the fakes")

	var audited int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Where("area = ? AND action = ?", "update", "start").Count(&audited).Error)
	assert.EqualValues(t, 3, audited)

	// a finished rollout cannot be resumed, skipped or aborted again
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", "/api/v1/updates/rollouts/"+started.ID+"/resume", "", "", nil).Code)
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", "/api/v1/updates/rollouts/"+started.ID+"/abort", "", "", nil).Code)

	// but it is still rolled back from its restore points; the answer is JSON, which the page reads
	node := started.Nodes[0].Step.Node
	rec = agentCall(srv, "POST", "/api/v1/updates/rollouts/"+started.ID+"/rollback", "", "", map[string]any{"node": node})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.True(t, json.Valid(rec.Body.Bytes()), "the rollback answer must be JSON, got %q", rec.Body.String())
	require.Eventually(t, func() bool {
		rec := agentCall(srv, "GET", "/api/v1/updates/rollouts/"+started.ID, "", "", nil)
		var r rollout.Rollout
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &r) != nil {
			return false
		}
		for _, ns := range r.Nodes {
			if ns.Step.Node == node {
				return ns.RolledBack
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a finished update's node should be rolled back")
}

func TestRolloutRoutesRefusals(t *testing.T) {
	srv, _, _ := rolloutServer(t, nil)
	cases := []struct {
		name, method, path string
		body               any
		want               int
	}{
		{"no body", "POST", "/api/v1/updates/rollouts", "x", http.StatusBadRequest},
		{"an unknown scope", "POST", "/api/v1/updates/rollouts", map[string]any{"cluster": "home", "scope": "weekly"}, http.StatusBadRequest},
		{"pause unknown", "POST", "/api/v1/updates/rollouts/ro-nope/pause", nil, http.StatusNotFound},
		{"unknown cluster", "POST", "/api/v1/updates/rollouts", map[string]any{"cluster": "ghost", "scope": "all"}, http.StatusNotFound},
		{"unknown rollout", "GET", "/api/v1/updates/rollouts/ro-nope", nil, http.StatusNotFound},
		{"abort unknown", "POST", "/api/v1/updates/rollouts/ro-nope/abort", nil, http.StatusNotFound},
		{"skip unknown", "POST", "/api/v1/updates/rollouts/ro-nope/skip", nil, http.StatusNotFound},
		{"resume unknown", "POST", "/api/v1/updates/rollouts/ro-nope/resume", nil, http.StatusNotFound},
		{"rollback needs a node", "POST", "/api/v1/updates/rollouts/ro-nope/rollback", map[string]any{}, http.StatusBadRequest},
		{"rollback unknown rollout", "POST", "/api/v1/updates/rollouts/ro-nope/rollback", map[string]any{"node": "w1"}, http.StatusNotFound},
		{"release needs a node", "POST", "/api/v1/updates/rollouts/ro-nope/release", map[string]any{}, http.StatusBadRequest},
		{"release unknown rollout", "POST", "/api/v1/updates/rollouts/ro-nope/release", map[string]any{"node": "w1"}, http.StatusNotFound},
	}
	for _, c := range cases {
		var body any = c.body
		if s, ok := c.body.(string); ok {
			body = nil
			_ = s
		}
		rec := agentCall(srv, c.method, c.path, "", "", body)
		assert.Equal(t, c.want, rec.Code, c.name+": "+rec.Body.String())
	}
}

func TestRolloutRoutesWithoutTheAgentAreNotImplemented(t *testing.T) {
	srv, _ := systemServerWith(t, nil)
	for _, p := range []string{"GET /api/v1/updates/rollouts", "POST /api/v1/updates/rollouts"} {
		method, path, _ := splitOnce(p)
		rec := agentCall(srv, method, path, "", "", map[string]any{"cluster": "home"})
		assert.Equal(t, http.StatusNotImplemented, rec.Code, p)
	}
}

func splitOnce(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

func TestARunningRolloutComesBackPausedAfterARestartAndIsNotContinued(t *testing.T) {
	var id string
	srv, db, _ := rolloutServer(t, func(db *storage.Database) {
		st := services.NewRolloutStore(db)
		r, err := rollout.New("ro-cut", "home", updateplan.Plan{Batches: []updateplan.Batch{{Cluster: "home", Steps: []updateplan.Step{{Node: "w1", Packages: true}}}}})
		require.NoError(t, err)
		require.NoError(t, st.Create(r))
		r.Status = rollout.StatusRunning
		r.Nodes[0].InFlight, r.Nodes[0].Changed, r.Nodes[0].Phase = "packages", true, rollout.PhaseDrained
		require.NoError(t, st.Save(r))
		id = r.ID
	})
	rec := agentCall(srv, "GET", "/api/v1/updates/rollouts/"+id, "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var r rollout.Rollout
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r))
	assert.Equal(t, rollout.StatusPaused, r.Status)
	assert.Contains(t, r.Message, "restart of the controller")
	assert.True(t, r.Nodes[0].Changed)

	// nothing ran by itself, and the node is still locked
	time.Sleep(200 * time.Millisecond)
	got, err := services.NewRolloutStore(db).Load(id)
	require.NoError(t, err)
	assert.Equal(t, rollout.StatusPaused, got.Status)
	rec = agentCall(srv, "POST", "/api/v1/updates/rollouts", "", "", map[string]any{"cluster": "home", "scope": "all", "allow_low_quorum": true, "confirmed_api_host": true})
	assert.Equal(t, http.StatusConflict, rec.Code, "w1 is locked by the paused rollout: "+rec.Body.String())
}

func readyNodes(names ...string) services.KubeStateFactory {
	st := map[string]k8s.NodeState{}
	for _, n := range names {
		st[n] = k8s.NodeState{Ready: true, KubeletVersion: "v1.34.12+k3s1"}
	}
	return func([]byte) (services.KubeStateReader, error) { return fakeKubeState{st}, nil }
}

func TestUpdateRoutesNeedTheRightRole(t *testing.T) {
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	agent := &rolloutFakeAgent{}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db,
		WithAuthManager(am), WithK3sAgent(idleAgent{}), WithKubeNodes(func([]byte) (services.KubeNodeManager, error) { return noKube{}, nil }),
		WithUpdateAgent(agent, readyNodes()), WithRolloutAgent(agent, func([]byte) (adapters.KubeOps, error) { return rolloutFakeKube{}, nil }))
	t.Cleanup(srv.agentWatcher.Close)
	t.Cleanup(func() { srv.updates.Close() })
	tokens := map[string]string{}
	for i, role := range []string{"admin", "operator", "viewer"} {
		require.NoError(t, db.DB().Create(&models.User{ID: uint(i + 1), Username: role, PasswordHash: "x", Role: role}).Error)
		tokens[role], err = am.GenerateSessionToken(fmt.Sprint(i+1), role, role, "access", 0)
		require.NoError(t, err)
	}
	call := func(method, path, role string) int {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tokens[role])
		req.RemoteAddr = fmt.Sprintf("10.8.%d.%d:40000", (callSeq.Add(1)>>8)&255, callSeq.Load()&255)
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec.Code
	}
	// reading is for operators and up, changing for admins only
	for _, p := range []string{"GET /api/v1/updates/rollouts", "GET /api/v1/updates/rollouts/ro-x", "POST /api/v1/updates/plan"} {
		method, path, _ := splitOnce(p)
		assert.Equal(t, http.StatusForbidden, call(method, path, "viewer"), p+" as viewer")
		assert.NotEqual(t, http.StatusForbidden, call(method, path, "operator"), p+" as operator")
	}
	for _, p := range []string{"POST /api/v1/updates/rollouts", "POST /api/v1/updates/rollouts/ro-x/resume", "POST /api/v1/updates/rollouts/ro-x/skip",
		"POST /api/v1/updates/rollouts/ro-x/abort", "POST /api/v1/updates/rollouts/ro-x/pause", "POST /api/v1/updates/rollouts/ro-x/rollback", "POST /api/v1/updates/rollouts/ro-x/release",
		"GET /api/v1/updates/rollouts/ro-x/cluster-rollback", "POST /api/v1/updates/rollouts/ro-x/cluster-rollback", "POST /api/v1/updates/rollouts/ro-x/cluster-rollback/cancel"} {
		method, path, _ := splitOnce(p)
		assert.Equal(t, http.StatusForbidden, call(method, path, "viewer"), p+" as viewer")
		assert.Equal(t, http.StatusForbidden, call(method, path, "operator"), p+" as operator")
		assert.NotEqual(t, http.StatusForbidden, call(method, path, "admin"), p+" as admin")
	}
}
