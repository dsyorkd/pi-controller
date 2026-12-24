package integration

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/agentclient"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

func joinBody(token, name, mac string) map[string]interface{} {
	return map[string]interface{}{
		"join_token": token, "name": name, "ip_address": "10.0.0.7", "mac_address": mac,
		"architecture": "arm64", "cpu_cores": 4,
	}
}

func TestJoinFlow(t *testing.T) {
	srv := newAuthServer(t)
	admin := login(t, srv)

	// Creating tokens needs a signed-in admin
	assert.Equal(t, http.StatusUnauthorized,
		postJSON(t, srv, "/api/v1/join-tokens", map[string]string{}, "").Code)

	w := postJSON(t, srv, "/api/v1/join-tokens", map[string]string{"description": "rack 1"}, admin.AccessToken)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.NotEmpty(t, created.Token)

	// A node joins with the token alone, no login needed
	w = postJSON(t, srv, "/api/v1/join", joinBody(created.Token, "pi-one", "02:00:00:00:aa:01"), "")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var joined struct {
		Node       models.Node `json:"node"`
		AgentToken string      `json:"agent_token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &joined))
	assert.Equal(t, "pi-one", joined.Node.Name)
	assert.NotEmpty(t, joined.AgentToken)

	// The agent token never appears when nodes are read back
	got := getWithToken(srv, "/api/v1/nodes", admin.AccessToken)
	require.Equal(t, http.StatusOK, got.Code)
	assert.NotContains(t, got.Body.String(), joined.AgentToken)

	// A token works once
	again := postJSON(t, srv, "/api/v1/join", joinBody(created.Token, "pi-two", "02:00:00:00:aa:02"), "")
	assert.Equal(t, http.StatusUnauthorized, again.Code)

	// Garbage tokens are refused
	bad := postJSON(t, srv, "/api/v1/join", joinBody("pij_deadbeef", "pi-three", "02:00:00:00:aa:03"), "")
	assert.Equal(t, http.StatusUnauthorized, bad.Code)
}

func TestJoinTokenExpires(t *testing.T) {
	srv := newAuthServer(t)
	admin := login(t, srv)

	w := postJSON(t, srv, "/api/v1/join-tokens", map[string]string{"ttl": "1ns"}, admin.AccessToken)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	time.Sleep(5 * time.Millisecond)

	w = postJSON(t, srv, "/api/v1/join", joinBody(created.Token, "pi-late", "02:00:00:00:bb:01"), "")
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Lifetimes beyond the cap are rejected
	w = postJSON(t, srv, "/api/v1/join-tokens", map[string]string{"ttl": "48h"}, admin.AccessToken)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// A node that joined is reachable with the token it was issued, and no other.
func TestJoinedNodeTokenReachesItsAgent(t *testing.T) {
	db, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	store := storage.NewForTestWithDB(db, logger.Default())
	join := services.NewJoinService(store, logger.Default())

	plain, _, err := join.CreateToken("test", time.Minute)
	require.NoError(t, err)
	res, err := join.Join(services.JoinRequest{Token: plain, Name: "pi-agent-1", IPAddress: "127.0.0.1", MACAddress: "02:00:00:00:cc:01"})
	require.NoError(t, err)

	led := &models.GPIODevice{Name: "led", PinNumber: 18, Direction: models.GPIODirectionOutput, PullMode: models.GPIOPullNone,
		DeviceType: models.GPIODeviceTypeDigital, Status: models.GPIOStatusActive, NodeID: res.Node.ID}
	require.NoError(t, db.Create(led).Error)

	port := freePort(t)
	startAgentWith(t, &agent.Config{Address: "127.0.0.1", Port: port, Token: res.AgentToken})

	svc := services.NewGPIOService(store, logger.Default())

	// No default token: the node's own token is what opens the agent
	client := agentclient.New(port, 3*time.Second)
	t.Cleanup(func() { _ = client.Close() })
	svc.SetAgent(client)
	require.NoError(t, svc.Write(led.ID, 1))

	// Re-joining rotates the token, so the old one stops working
	plain2, _, err := join.CreateTokenFor("rejoin", time.Minute, true)
	require.NoError(t, err)
	res2, err := join.Join(services.JoinRequest{Token: plain2, Name: "pi-agent-1", IPAddress: "127.0.0.1", MACAddress: "02:00:00:00:cc:01"})
	require.NoError(t, err)
	assert.Equal(t, res.Node.ID, res2.Node.ID, "same MAC keeps the same node")
	assert.NotEqual(t, res.AgentToken, res2.AgentToken)

	err = svc.Write(led.ID, 0)
	require.Error(t, err, "agent still holds the old token")
	assert.True(t, services.IsAgentUnavailable(err))
}
