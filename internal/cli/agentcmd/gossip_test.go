package agentcmd

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/logger"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

func gossipConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	key := filepath.Join(t.TempDir(), "fleet.key")
	require.NoError(t, os.WriteFile(key, []byte("fleet-secret-for-tests"), 0o600))
	cfg.Fleet = config.FleetConfig{Enabled: true, AdvertiseAddr: "127.0.0.1", SecretFile: key}
	return cfg
}

func TestAnAgentOnlyNodeAppearsInTheFleetAsOneThatDoesNotServe(t *testing.T) {
	log := logger.Default()
	serverCfg := gossipConfig(t)
	server := testutils.WithFreePort(t, func(port int) (*fleet.Fleet, error) {
		serverCfg.Fleet.Port = port
		return fleet.StartFromConfig(serverCfg, "pi-03", fleet.Meta{Serves: true, APIPort: 8080}, nil, log)
	})
	t.Cleanup(func() { _ = server.Leave() })

	agentCfg := gossipConfig(t)
	agentCfg.Fleet.SecretFile = serverCfg.Fleet.SecretFile
	agentCfg.Fleet.Seeds = []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(server.Port()))}
	leave := testutils.WithFreePort(t, func(port int) (func(), error) {
		agentCfg.Fleet.Port = port
		return startAgentGossip(agentCfg, log)
	})
	t.Cleanup(leave)

	host, _ := os.Hostname()
	require.Eventually(t, func() bool {
		for _, m := range server.Members() {
			if m.Name == host {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "the serving node sees the agent")
	for _, m := range server.Members() {
		if m.Name == host {
			assert.False(t, m.Serves, "an agent-only node never counts as serving the UI")
			assert.Zero(t, m.APIPort)
		}
	}
}

func TestAgentGossipDoesNothingWhenTheFleetIsOff(t *testing.T) {
	leave, err := startAgentGossip(&config.Config{}, logger.Default())
	require.NoError(t, err)
	leave() // safe to call
}

func TestHostOnly(t *testing.T) {
	assert.Equal(t, "pi-03", hostOnly("pi-03:9090"))
	assert.Equal(t, "pi-03", hostOnly("pi-03"))
	assert.Equal(t, "10.0.0.3", hostOnly("10.0.0.3:9090"))
}
