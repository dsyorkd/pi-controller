package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/agentclient"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// The controller reaches a node's K3s lifecycle RPCs with that node's own
// token. Only read-only and invalid calls are made here: a valid install would
// run the real K3s installer on the test machine.
func TestControllerCallsAgentK3sRPCs(t *testing.T) {
	port := freePort(t)
	startAgentWith(t, &agent.Config{Address: "127.0.0.1", Port: port, Token: "node-token"})
	ctx := context.Background()

	node := &models.Node{IPAddress: "127.0.0.1", AgentToken: "node-token"}
	client := agentclient.New(port, 3*time.Second)
	t.Cleanup(func() { _ = client.Close() })

	st, err := client.K3sStatus(ctx, node, true)
	require.NoError(t, err)
	assert.Equal(t, pb.K3SPhase_K3S_PHASE_NOT_INSTALLED, st.Phase)
	assert.Empty(t, st.NodeToken)

	// The agent refuses a request it can see is invalid, before running anything
	err = client.InstallK3s(ctx, node, &pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "http://insecure:6443", Token: "x"})
	assert.Error(t, err)

	// Nothing is installed, so there is nothing to remove
	assert.Error(t, client.UninstallK3s(ctx, node))

	// Another node's token does not open this agent
	other := &models.Node{IPAddress: "127.0.0.1", AgentToken: "someone-elses"}
	_, err = client.K3sStatus(ctx, other, false)
	assert.Error(t, err)
}
