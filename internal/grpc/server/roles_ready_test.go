package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func TestGRPCAnswersUnavailableUntilTheNodeHasCaughtUp(t *testing.T) {
	s, am := newTestServer(t)
	ctx := ctxWithRole(t, am, middleware.RoleViewer)
	behind := true
	am.SetReady(func() bool { return !behind })

	_, err := s.ListClusters(ctx, &pb.ListClustersRequest{})
	assert.Equal(t, codes.Unavailable, code(err))
	behind = false
	_, err = s.ListClusters(ctx, &pb.ListClustersRequest{})
	assert.NoError(t, err)
}
