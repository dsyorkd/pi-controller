package agentclient

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeAgent struct {
	pb.PiAgentServiceClient
	configured []pb.AgentGPIODirection
}

func (f *fakeAgent) ConfigureGPIOPin(_ context.Context, req *pb.ConfigureGPIOPinRequest, _ ...grpc.CallOption) (*pb.ConfigureGPIOPinResponse, error) {
	f.configured = append(f.configured, req.Direction)
	return &pb.ConfigureGPIOPinResponse{Success: true}, nil
}

func TestPinIsReconfiguredOnlyWhenItsSetupChanges(t *testing.T) {
	c := &Client{configured: map[string]pinSetup{}}
	agent := &fakeAgent{}
	dev := &models.GPIODevice{PinNumber: 27, Direction: models.GPIODirectionInput}
	apply := func() { require.NoError(t, c.ensureConfigured(context.Background(), "a", agent, dev)) }

	apply()
	apply()
	dev.Direction = models.GPIODirectionOutput
	apply()
	dev.Direction = models.GPIODirectionInput
	apply()

	assert.Equal(t, []pb.AgentGPIODirection{
		pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_INPUT,
		pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_OUTPUT,
		pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_INPUT,
	}, agent.configured)
}

// A connection nobody has used for a while is closed, with its pin state, so
// removed nodes do not pile up for the life of the controller.
func TestIdleConnectionsAreClosed(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	c := New(9091, time.Second)
	c.clock = func() time.Time { return now }
	t.Cleanup(func() { _ = c.Close() })

	kept := &models.Node{ID: 2}
	lazy := func() *grpc.ClientConn { // dials nothing until a call is made
		cc, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		return cc
	}
	c.conns["1@10.0.0.5:9091"] = &agentConn{conn: lazy(), used: now}
	c.conns["2@10.0.0.6:9091"] = &agentConn{conn: lazy(), used: now}
	c.configured["10.0.0.5:9091/gpio-17"] = pinSetup{}
	require.Len(t, c.conns, 2)

	now = now.Add(idleAfter / 2)
	_, _, err := c.agent(kept, "10.0.0.6") // still in use
	require.NoError(t, err)
	now = now.Add(idleAfter/2 + 2*time.Minute)
	_, _, err = c.agent(kept, "10.0.0.6")
	require.NoError(t, err)

	assert.Len(t, c.conns, 1, "the unused connection is gone")
	assert.Contains(t, c.conns, "2@10.0.0.6:9091")
	assert.Empty(t, c.configured, "and so is its pin state")
}

// Closing an idle connection forgets the connection and its in-memory GPIO
// state only. The saved certificate pin stays, so the next connection to that
// node still has to present the certificate that was pinned, never "whatever
// it sees".
func TestClosingAnIdleConnectionKeepsTheSavedCertificatePin(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	pins := &MemPins{}
	c := New(9091, time.Second, WithPins(pins))
	c.clock = func() time.Time { return now }
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, pins.SetPin(7, "sha256:abc"))

	cc, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	c.conns["7@10.0.0.5:9091"] = &agentConn{conn: cc, used: now}

	now = now.Add(idleAfter + 2*time.Minute)
	c.mu.Lock()
	c.sweepIdle(now)
	c.mu.Unlock()
	require.Empty(t, c.conns, "the idle connection was closed")

	fp, ok := pins.Pin(7)
	assert.True(t, ok, "the pin is still there")
	assert.Equal(t, "sha256:abc", fp)
}

// tokenOf is the bearer token a call to node would carry, or "" when it would carry none.
func tokenOf(c *Client, node *models.Node) string {
	md, _ := metadata.FromOutgoingContext(c.tokenCtx(context.Background(), node))
	if v := md.Get("authorization"); len(v) > 0 {
		return strings.TrimPrefix(v[0], "Bearer ")
	}
	return ""
}

func TestTheSharedDefaultTokenGoesOnlyToLegacyNodes(t *testing.T) {
	legacyID := uint(1)
	c := New(0, time.Second, WithToken("shared-default"), WithSharedToken(func(n *models.Node) bool { return n.ID == legacyID }))

	old := &models.Node{}
	old.ID = legacyID
	assert.Equal(t, "shared-default", tokenOf(c, old), "a node from before agent tokens still gets the shared one")

	added := &models.Node{}
	added.ID = 2
	assert.Empty(t, tokenOf(c, added), "a node added later without its own token gets none")

	own := &models.Node{AgentToken: "its-own"}
	own.ID = 2
	assert.Equal(t, "its-own", tokenOf(c, own))
	own.ID = legacyID
	assert.Equal(t, "its-own", tokenOf(c, own), "a node's own token always wins")

	plain := New(0, time.Second, WithToken("shared-default"))
	assert.Empty(t, tokenOf(plain, old), "without a shared-token check the shared token is never sent")
}

func TestAFlaggedNodeGetsNoTokenAtAll(t *testing.T) {
	c := New(0, time.Second, WithToken("shared-default"), WithSharedToken(func(*models.Node) bool { return true }))
	n := &models.Node{SecretUnreadable: true}
	n.ID = 1
	assert.Empty(t, tokenOf(c, n), "not the shared token either")
	n.AgentToken = "left-over"
	assert.Empty(t, tokenOf(c, n))
}
