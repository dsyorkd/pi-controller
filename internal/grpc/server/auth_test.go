package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/storage"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func newTestServer(t *testing.T) (*PiControllerServer, *middleware.AuthManager) {
	t.Helper()
	db, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	log := logger.Default()
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	return NewPiControllerServer(storage.NewForTestWithDB(db, log), log, am), am
}

func ctxWithRole(t *testing.T, am *middleware.AuthManager, role string) context.Context {
	t.Helper()
	tok, err := am.GenerateToken("1", role, middleware.TokenTypeAccess)
	require.NoError(t, err)
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))
}

func code(err error) codes.Code { return status.Code(err) }

func TestGRPCRejectsAnonymousCallers(t *testing.T) {
	s, _ := newTestServer(t)
	ctx := context.Background()

	_, err := s.CreateNode(ctx, &pb.CreateNodeRequest{Name: "n", IpAddress: "10.0.0.1", MacAddress: "02:00:00:00:00:01"})
	assert.Equal(t, codes.Unauthenticated, code(err))
	_, err = s.CreateCluster(ctx, &pb.CreateClusterRequest{Name: "c"})
	assert.Equal(t, codes.Unauthenticated, code(err))
	_, err = s.GetNode(ctx, &pb.GetNodeRequest{Id: 1})
	assert.Equal(t, codes.Unauthenticated, code(err))
	_, err = s.GetCluster(ctx, &pb.GetClusterRequest{Id: 1})
	assert.Equal(t, codes.Unauthenticated, code(err))
	_, err = s.ListClusters(ctx, &pb.ListClustersRequest{})
	assert.Equal(t, codes.Unauthenticated, code(err))

	// Health stays public so agents can heartbeat
	_, err = s.Health(ctx, &pb.HealthRequest{})
	assert.NoError(t, err)
}

func TestGRPCEnforcesRoles(t *testing.T) {
	s, am := newTestServer(t)

	req := &pb.CreateNodeRequest{Name: "n1", IpAddress: "10.0.0.1", MacAddress: "02:00:00:00:00:02"}

	// A viewer can read but not create
	viewer := ctxWithRole(t, am, middleware.RoleViewer)
	_, err := s.CreateNode(viewer, req)
	assert.Equal(t, codes.PermissionDenied, code(err))
	_, err = s.ListClusters(viewer, &pb.ListClustersRequest{})
	assert.NoError(t, err)

	// An operator cannot register a node by hand (it names where credentials go)
	op := ctxWithRole(t, am, middleware.RoleOperator)
	_, err = s.CreateNode(op, req)
	assert.Equal(t, codes.PermissionDenied, code(err))

	// An admin can
	admin := ctxWithRole(t, am, middleware.RoleAdmin)
	node, err := s.CreateNode(admin, req)
	require.NoError(t, err)
	_, err = s.GetNode(viewer, &pb.GetNodeRequest{Id: node.Id})
	assert.NoError(t, err)
}

func TestGRPCClusterRoles(t *testing.T) {
	s, am := newTestServer(t)
	viewer := ctxWithRole(t, am, middleware.RoleViewer)
	op := ctxWithRole(t, am, middleware.RoleOperator)

	_, err := s.CreateCluster(viewer, &pb.CreateClusterRequest{Name: "c1"})
	assert.Equal(t, codes.PermissionDenied, code(err))

	cluster, err := s.CreateCluster(op, &pb.CreateClusterRequest{Name: "c1"})
	require.NoError(t, err)

	got, err := s.GetCluster(viewer, &pb.GetClusterRequest{Id: cluster.Id})
	require.NoError(t, err)
	assert.Equal(t, "c1", got.Name)
}

func TestGRPCCreateNodeValidatesInput(t *testing.T) {
	s, am := newTestServer(t)
	ctx := ctxWithRole(t, am, middleware.RoleAdmin)

	bad := []*pb.CreateNodeRequest{
		{Name: "bad name; DROP", IpAddress: "10.0.0.1", MacAddress: "02:00:00:00:00:01"},
		{Name: "n1", IpAddress: "not-an-ip", MacAddress: "02:00:00:00:00:01"},
		{Name: "n1", IpAddress: "10.0.0.1", MacAddress: "zz"},
	}
	for _, req := range bad {
		_, err := s.CreateNode(ctx, req)
		assert.Equal(t, codes.InvalidArgument, code(err), "%+v", req)
	}

	n, err := s.CreateNode(ctx, &pb.CreateNodeRequest{Name: "n1", IpAddress: "10.0.0.1", MacAddress: "02:00:00:00:00:01"})
	require.NoError(t, err)
	assert.Equal(t, "n1", n.Name)

	_, err = s.CreateNode(ctx, &pb.CreateNodeRequest{Name: "n1", IpAddress: "10.0.0.2", MacAddress: "02:00:00:00:00:02"})
	assert.Equal(t, codes.AlreadyExists, code(err))
}
