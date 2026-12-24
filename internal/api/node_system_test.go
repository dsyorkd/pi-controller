package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeSystemAgent struct{ err error }

func (f fakeSystemAgent) SystemInventory(_ context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetSystemInventoryResponse{
		Hostname: n.Name, PackageManager: "apt", Architecture: "arm64", Timestamp: timestamppb.Now(),
		BlockDevices: []*pb.BlockDeviceInfo{{Name: "sda", SizeBytes: 500107862016, Type: "disk"}},
	}, nil
}

func systemServer(t *testing.T, agent *fakeSystemAgent) (*Server, *storage.Database) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	var opts []Option
	if agent != nil {
		opts = append(opts, WithSystemAgent(agent))
	}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, opts...)
	return srv, db
}

func TestNodeSystemInventoryRoute(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	rec := agentCall(srv, "GET", "/api/v1/nodes/1/system", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		NodeID    uint `json:"node_id"`
		Inventory struct {
			Hostname     string `json:"hostname"`
			Architecture string `json:"architecture"`
			BlockDevices []struct {
				Name      string `json:"name"`
				SizeBytes int64  `json:"size_bytes"`
			} `json:"block_devices"`
		} `json:"inventory"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "pi-04", out.Inventory.Hostname)
	assert.Equal(t, int64(500107862016), out.Inventory.BlockDevices[0].SizeBytes)
	assert.NotContains(t, rec.Body.String(), `"timestamp"`)

	assert.Equal(t, http.StatusNotFound, agentCall(srv, "GET", "/api/v1/nodes/99/system", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "GET", "/api/v1/nodes/abc/system", "", "", nil).Code)
}

func TestNodeSystemInventoryAgentDownAndMissing(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{err: errors.New("connection refused")})
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	assert.Equal(t, http.StatusBadGateway, agentCall(srv, "GET", "/api/v1/nodes/1/system", "", "", nil).Code)

	srvOld, dbOld := systemServer(t, &fakeSystemAgent{err: status.Error(codes.Unimplemented, "unknown method GetSystemInventory")})
	require.NoError(t, dbOld.DB().Create(&models.Node{Name: "pi-05", IPAddress: "10.0.0.5", MACAddress: "02:00:00:00:00:05", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	rec := agentCall(srvOld, "GET", "/api/v1/nodes/1/system", "", "", nil)
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
	assert.Contains(t, rec.Body.String(), "too old")

	noAgent, _ := systemServer(t, nil)
	assert.Equal(t, http.StatusNotImplemented, agentCall(noAgent, "GET", "/api/v1/nodes/1/system", "", "", nil).Code)
}
