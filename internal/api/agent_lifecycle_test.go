package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

var callSeq atomic.Int64

type idleAgent struct{}

func (idleAgent) InstallK3s(context.Context, *models.Node, *pb.InstallK3SRequest) error { return nil }
func (idleAgent) UninstallK3s(context.Context, *models.Node) error                      { return nil }
func (idleAgent) K3sStatus(context.Context, *models.Node, bool) (*pb.GetK3SStatusResponse, error) {
	return &pb.GetK3SStatusResponse{Phase: pb.K3SPhase_K3S_PHASE_NOT_INSTALLED}, nil
}

type noKube struct{}

func (noKube) DrainNode(context.Context, string) error                   { return nil }
func (noKube) DeleteNode(context.Context, string) error                  { return nil }
func (noKube) NodeNotReady(context.Context, string) (bool, error)        { return true, nil }
func (noKube) ListServerNodes(context.Context) ([]k8s.ServerNode, error) { return nil, nil }
func (noKube) NodeExists(context.Context, string) (bool, error)          { return false, nil }
func (noKube) EnsurePiNodeCRD(context.Context) error                     { return nil }
func (noKube) SyncPiNode(context.Context, k8s.PiNodeState) error         { return nil }
func (noKube) DeletePiNode(context.Context, string) error                { return nil }

func lifecycleServer(t *testing.T) (*Server, *storage.Database) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db,
		WithK3sAgent(idleAgent{}), WithKubeNodes(func([]byte) (services.KubeNodeManager, error) { return noKube{}, nil }))
	t.Cleanup(srv.agentWatcher.Close)
	return srv, db
}

func agentCall(srv *Server, method, path, node, token string, body interface{}) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Pi-Node", node)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// A fresh client address per call: the rate limiter exempts nobody.
	req.RemoteAddr = fmt.Sprintf("10.9.%d.%d:40000", (callSeq.Add(1)>>8)&255, callSeq.Load()&255)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestAgentLifecycleRoutes(t *testing.T) {
	srv, db := lifecycleServer(t)
	cluster := &models.Cluster{Name: "home", Status: models.ClusterStatusActive}
	require.NoError(t, db.DB().Create(cluster).Error)
	worker := &models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", AgentToken: "good", ClusterID: &cluster.ID, Role: models.NodeRoleWorker, Status: models.NodeStatusReady}
	server := &models.Node{Name: "pi-03", IPAddress: "10.0.0.3", MACAddress: "02:00:00:00:00:03", AgentToken: "srv", ClusterID: &cluster.ID, Role: models.NodeRoleMaster, Status: models.NodeStatusReady}
	require.NoError(t, db.DB().Create(worker).Error)
	require.NoError(t, db.DB().Create(server).Error)

	t.Run("credentials are required and must match the node", func(t *testing.T) {
		for _, c := range [][2]string{{"pi-04", ""}, {"pi-04", "srv"}, {"ghost", "good"}} {
			assert.Equal(t, http.StatusUnauthorized, agentCall(srv, "POST", "/api/v1/agent/maintenance", c[0], c[1], nil).Code, c)
			assert.Equal(t, http.StatusUnauthorized, agentCall(srv, "POST", "/api/v1/agent/uninstall", c[0], c[1], nil).Code, c)
		}
	})

	t.Run("upgrade mode starts and ends", func(t *testing.T) {
		rec := agentCall(srv, "POST", "/api/v1/agent/maintenance", "pi-04", "good", map[string]string{"duration": "30m"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var n models.Node
		require.NoError(t, db.DB().First(&n, worker.ID).Error)
		require.NotNil(t, n.MaintenanceUntil)
		assert.True(t, n.InMaintenance(n.MaintenanceUntil.Add(-29*60*1e9)))

		assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/agent/maintenance", "pi-04", "good", map[string]string{"duration": "soon"}).Code)
		assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/agent/maintenance", "pi-04", "good", map[string]string{"duration": "72h"}).Code)

		require.Equal(t, http.StatusOK, agentCall(srv, "DELETE", "/api/v1/agent/maintenance", "pi-04", "good", nil).Code)
		var after models.Node
		require.NoError(t, db.DB().First(&after, worker.ID).Error)
		assert.Nil(t, after.MaintenanceUntil)
	})

	t.Run("operators can set upgrade mode from the API", func(t *testing.T) {
		rec := agentCall(srv, "POST", "/api/v1/nodes/1/maintenance", "", "", map[string]string{"duration": "10m"})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, http.StatusOK, agentCall(srv, "DELETE", "/api/v1/nodes/1/maintenance", "", "", nil).Code)
	})

	t.Run("a server of an active cluster cannot uninstall itself", func(t *testing.T) {
		rec := agentCall(srv, "POST", "/api/v1/agent/uninstall", "pi-03", "srv", nil)
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var n models.Node
		assert.NoError(t, db.DB().First(&n, server.ID).Error)
	})

	t.Run("a worker uninstalls and is gone", func(t *testing.T) {
		rec := agentCall(srv, "POST", "/api/v1/agent/uninstall", "pi-04", "good", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var n models.Node
		assert.Error(t, db.DB().First(&n, worker.ID).Error)
	})
}
