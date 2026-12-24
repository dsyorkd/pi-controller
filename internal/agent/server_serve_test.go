package agent

import (
	"context"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// If the gRPC server stops serving by itself, the agent hears about it and can
// exit, instead of running on with nothing listening.
func TestServeFailureIsReported(t *testing.T) {
	s := &Server{address: "127.0.0.1:0", logger: logger.Default(), server: grpc.NewServer(), serveErr: make(chan error, 1)}
	s.server.Stop() // Serve on a stopped server fails at once
	require.NoError(t, s.Start(context.Background()))
	select {
	case err := <-s.Errors():
		assert.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the failure was only logged")
	}
}
