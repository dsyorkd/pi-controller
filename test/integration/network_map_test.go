package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// fakeNetworkAgent answers per node IP; a missing IP is an unreachable agent.
type fakeNetworkAgent struct {
	byIP map[string]*pb.GetNetworkInfoResponse
}

func (a fakeNetworkAgent) NetworkInfo(_ context.Context, n *models.Node) (*pb.GetNetworkInfoResponse, error) {
	if r, ok := a.byIP[n.IPAddress]; ok {
		return r, nil
	}
	return nil, errors.New("agent unreachable")
}

func TestNetworkMapOverREST(t *testing.T) {
	db, log := newTestDB(t)
	lan := &pb.GetNetworkInfoResponse{
		DefaultGateway: "10.5.0.1", DefaultGatewayInterface: "eth0",
		Interfaces: []*pb.NetworkInterfaceInfo{{Name: "eth0", Up: true, Kind: "physical", Addresses: []string{"10.5.0.10/24"}}},
	}
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithNetworkAgent(fakeNetworkAgent{byIP: map[string]*pb.GetNetworkInfoResponse{"10.5.0.10": lan}}))

	require.NoError(t, db.DB().Create(&models.Node{Name: "up", IPAddress: "10.5.0.10", MACAddress: "02:00:00:00:05:01", AgentToken: "a"}).Error)
	require.NoError(t, db.DB().Create(&models.Node{Name: "down", IPAddress: "10.5.0.11", MACAddress: "02:00:00:00:05:02", AgentToken: "a"}).Error)

	rec := doRequest(srv, "GET", "/api/v1/network/map")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var m struct {
		Nodes []struct {
			Name      string `json:"name"`
			Reachable bool   `json:"reachable"`
		} `json:"nodes"`
		Segments []struct {
			ID string `json:"id"`
		} `json:"segments"`
		Devices []struct {
			Kind string `json:"kind"`
		} `json:"devices"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m))
	require.Len(t, m.Nodes, 2, "an unreachable node still appears")
	assert.Equal(t, "down", m.Nodes[0].Name)
	assert.False(t, m.Nodes[0].Reachable)
	assert.True(t, m.Nodes[1].Reachable)
	require.Len(t, m.Segments, 1)
	assert.Equal(t, "10.5.0.0/24", m.Segments[0].ID)
	require.Len(t, m.Devices, 1)
	assert.Equal(t, "router", m.Devices[0].Kind)
}

func TestNetworkMapNotEnabledWithoutAgent(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db)
	assert.Equal(t, http.StatusNotImplemented, doRequest(srv, "GET", "/api/v1/network/map").Code)
}
