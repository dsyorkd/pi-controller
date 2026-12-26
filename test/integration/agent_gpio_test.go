package integration

import (
	"context"
	"net"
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

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// gpioFixture creates a node at 127.0.0.1 with one output and one input device.
func gpioFixture(t *testing.T) (*services.GPIOService, *models.GPIODevice, *models.GPIODevice) {
	t.Helper()
	db, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	store := storage.NewForTestWithDB(db, logger.Default())

	node := &models.Node{Name: "agent-node", IPAddress: "127.0.0.1", MACAddress: "02:00:00:00:99:01", Role: models.NodeRoleWorker}
	require.NoError(t, db.Create(node).Error)
	out := &models.GPIODevice{Name: "led", PinNumber: 18, Direction: models.GPIODirectionOutput, PullMode: models.GPIOPullNone,
		DeviceType: models.GPIODeviceTypeDigital, Status: models.GPIOStatusActive, NodeID: node.ID}
	in := &models.GPIODevice{Name: "button", PinNumber: 19, Direction: models.GPIODirectionInput, PullMode: models.GPIOPullUp,
		DeviceType: models.GPIODeviceTypeDigital, Status: models.GPIOStatusActive, NodeID: node.ID}
	require.NoError(t, db.Create(out).Error)
	require.NoError(t, db.Create(in).Error)

	return services.NewGPIOService(store, logger.Default()), out, in
}

const testAgentToken = "test-agent-token"

func startAgent(t *testing.T, port int) {
	t.Helper()
	startAgentWith(t, &agent.Config{Address: "127.0.0.1", Port: port, Token: testAgentToken, TLSDir: t.TempDir()})
}

func startAgentWith(t *testing.T, cfg *agent.Config) {
	t.Helper()
	if cfg.TLSCertFile == "" && cfg.TLSDir == "" {
		cfg.TLSDir = t.TempDir()
	}
	srv, err := agent.NewServer(cfg, logger.Default())
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, srv.Initialize(ctx))
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() { _ = srv.Stop() })
}

func TestControllerDrivesAgentGPIO(t *testing.T) {
	svc, out, in := gpioFixture(t)
	port := freePort(t)
	startAgent(t, port)

	client := agentclient.New(port, 3*time.Second, agentclient.WithToken(testAgentToken), agentclient.WithSharedToken(allLegacy))
	t.Cleanup(func() { _ = client.Close() })
	svc.SetAgent(client)

	// Write goes through the agent and is persisted
	require.NoError(t, svc.Write(out.ID, 1))
	stored, err := svc.GetByID(out.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, stored.Value)

	// A second write must not re-configure (and so reset) the pin
	require.NoError(t, svc.Write(out.ID, 0))

	// Reading an input pin reaches the agent and records a reading
	read, err := svc.Read(in.ID)
	require.NoError(t, err)
	assert.Contains(t, []int{0, 1}, read.Value)
}

func TestAgentUnreachableFailsInsteadOfFaking(t *testing.T) {
	svc, out, in := gpioFixture(t)

	// Nothing is listening on this port
	client := agentclient.New(freePort(t), 500*time.Millisecond)
	t.Cleanup(func() { _ = client.Close() })
	svc.SetAgent(client)

	err := svc.Write(out.ID, 1)
	require.Error(t, err)
	assert.True(t, services.IsAgentUnavailable(err), "got %v", err)

	// The stored value must not change when the hardware write failed
	stored, err := svc.GetByID(out.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, stored.Value)

	_, err = svc.Read(in.ID)
	require.Error(t, err)
	assert.True(t, services.IsAgentUnavailable(err))
}
