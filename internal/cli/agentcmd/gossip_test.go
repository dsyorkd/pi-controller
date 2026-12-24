package agentcmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

func gossipConfig(t *testing.T, port int) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	key := filepath.Join(t.TempDir(), "fleet.key")
	require.NoError(t, os.WriteFile(key, []byte("fleet-secret-for-tests"), 0o600))
	cfg.Fleet = config.FleetConfig{Enabled: true, Port: port, AdvertiseAddr: "127.0.0.1", SecretFile: key}
	return cfg
}

func TestAnAgentOnlyNodeAppearsInTheFleetAsOneThatDoesNotServe(t *testing.T) {
	log := logger.Default()
	serverCfg := gossipConfig(t, 18971)
	server, err := fleet.StartFromConfig(serverCfg, "pi-03", fleet.Meta{Serves: true, APIPort: 8080}, nil, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Leave() })

	agentCfg := gossipConfig(t, 18972)
	agentCfg.Fleet.SecretFile = serverCfg.Fleet.SecretFile
	agentCfg.Fleet.Seeds = []string{"127.0.0.1:18971"}
	leave, err := startAgentGossip(agentCfg, log)
	require.NoError(t, err)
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
