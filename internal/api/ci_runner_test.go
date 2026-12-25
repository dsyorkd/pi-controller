package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const ciTestToken = "sample-value-for-tests"

// ciAgent is a node's agent that can also turn build jobs on and off.
type ciAgent struct {
	fakeSystemAgent
	on       bool
	enableAs *pb.EnableCIRunnerRequest
}

func (f *ciAgent) GetCIRunner(context.Context, *models.Node) (*pb.CIRunnerStatus, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.CIRunnerStatus{Enabled: f.on}, nil
}

func (f *ciAgent) EnableCIRunner(_ context.Context, _ *models.Node, req *pb.EnableCIRunnerRequest) (*pb.CIRunnerStatus, error) {
	f.enableAs = req
	if f.err != nil {
		return nil, f.err
	}
	f.on = true
	return &pb.CIRunnerStatus{Enabled: true, Name: req.Name, GitUrl: req.GitUrl}, nil
}

func (f *ciAgent) DisableCIRunner(context.Context, *models.Node) (*pb.CIRunnerStatus, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.on = false
	return &pb.CIRunnerStatus{}, nil
}

func ciServer(t *testing.T, agent services.SystemAgent) (*Server, *storage.Database) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, WithSystemAgent(agent))
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	return srv, db
}

func TestCIRunnerRoutesTurnBuildJobsOnAndOffAndKeepTheTokenOutOfTheRecord(t *testing.T) {
	agent := &ciAgent{}
	srv, db := ciServer(t, agent)

	rec := rawCall(srv, "GET", "/api/v1/nodes/1/ci-runner", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"enabled":true`)

	body := fmt.Sprintf(`{"git_url":"http://192.168.1.5:3030","token":%q,"name":"pi-ci-1"}`, ciTestToken)
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/ci-runner", "", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, ciTestToken, agent.enableAs.Token, "the node gets the token")
	assert.NotContains(t, rec.Body.String(), ciTestToken, "no answer holds it")
	var st struct {
		Enabled bool   `json:"enabled"`
		Name    string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
	assert.True(t, st.Enabled)
	assert.Equal(t, "pi-ci-1", st.Name)

	var acts []models.NodeAction
	require.NoError(t, db.DB().Order("id").Find(&acts).Error)
	require.Len(t, acts, 1)
	assert.Equal(t, "ci", acts[0].Area)
	assert.Equal(t, models.NodeActionOK, acts[0].Result)
	for _, text := range []string{acts[0].Detail, acts[0].Target, acts[0].Action} {
		assert.NotContains(t, text, ciTestToken, "the record of actions never holds the token")
	}
	assert.Contains(t, acts[0].Detail, "http://192.168.1.5:3030")

	rec = rawCall(srv, "DELETE", "/api/v1/nodes/1/ci-runner", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, agent.on)
	require.NoError(t, db.DB().Order("id").Find(&acts).Error)
	require.Len(t, acts, 2)
	assert.Equal(t, "disable", acts[1].Action)
}

func TestCIRunnerRoutesMapWhatTheNodeSays(t *testing.T) {
	agent := &ciAgent{}
	srv, db := ciServer(t, agent)
	body := fmt.Sprintf(`{"git_url":"ftp://x","token":%q}`, ciTestToken)

	agent.err = status.Error(codes.InvalidArgument, "the Git server address must look like http://192.168.1.20:3000")
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/ci-runner", "", body)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "must look like http://")

	agent.err = status.Error(codes.FailedPrecondition, "this node cannot run build jobs safely: cgroups v2 is not in use here")
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/ci-runner", "", body)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "cgroups v2")

	var acts []models.NodeAction
	require.NoError(t, db.DB().Order("id").Find(&acts).Error)
	require.Len(t, acts, 2)
	assert.Equal(t, models.NodeActionFailed, acts[1].Result)
	assert.NotContains(t, acts[1].Detail, ciTestToken)

	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/ci-runner", "", `not json`).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/ci-runner", "", `{"git_url":"http://x","token":"`+strings.Repeat("a", 300)+`"}`).Code)
	assert.Equal(t, http.StatusNotFound, rawCall(srv, "GET", "/api/v1/nodes/9/ci-runner", "", "").Code)
}

func TestCIRunnerIsTooOldWhenTheNodesAgentDoesNotKnowIt(t *testing.T) {
	srv, _ := ciServer(t, &fakeSystemAgent{})
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/ci-runner", "", "")
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
	assert.Contains(t, rec.Body.String(), "too old")
}

func TestCIRunnerRoutesAreForAdminsOnly(t *testing.T) {
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db, WithAuthManager(am), WithSystemAgent(&ciAgent{}))
	tokens := map[string]string{}
	for i, role := range []string{"admin", "operator", "viewer"} {
		require.NoError(t, db.DB().Create(&models.User{ID: uint(i + 1), Username: role, PasswordHash: "x", Role: role}).Error)
		tokens[role], err = am.GenerateSessionToken(fmt.Sprint(i+1), role, role, "access", 0)
		require.NoError(t, err)
	}
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	body := fmt.Sprintf(`{"git_url":"http://192.168.1.5:3030","token":%q}`, ciTestToken)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		for _, role := range []string{"viewer", "operator"} {
			assert.Equal(t, http.StatusForbidden, rawCall(srv, method, "/api/v1/nodes/1/ci-runner", tokens[role], body).Code, method+" "+role)
		}
		assert.Equal(t, http.StatusOK, rawCall(srv, method, "/api/v1/nodes/1/ci-runner", tokens["admin"], body).Code, method+" admin")
	}
}
