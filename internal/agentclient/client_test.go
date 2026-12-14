package agentclient

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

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
