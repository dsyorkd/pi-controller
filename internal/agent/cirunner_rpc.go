package agent

import (
	"context"
	"errors"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// ciRunnerFor makes the runner for this node. Tests replace it.
var ciRunnerFor = NewCIRunnerForThisNode

// ciMu lets one change of the runner run at a time.
var ciMu sync.Mutex

func ciStatusToProto(st CIRunnerStatus) *pb.CIRunnerStatus {
	return &pb.CIRunnerStatus{
		Enabled: st.Enabled, Running: st.Running, GitUrl: st.GitURL, Name: st.Name, Labels: st.Labels, Version: st.Version,
		NameServers: st.NameServers, GuardError: st.GuardError, Problems: st.Problems, Warnings: st.Warnings,
	}
}

// ciRPCError says whether a refusal is about what was asked for (the caller can fix it) or about the node.
func ciRPCError(err error) error {
	var in ciInputError
	if errors.As(err, &in) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Error(codes.FailedPrecondition, err.Error())
}

// GetCIRunner reports on build jobs on this node.
func (s *AgentService) GetCIRunner(ctx context.Context, _ *pb.GetCIRunnerRequest) (*pb.CIRunnerStatus, error) {
	return ciStatusToProto(ciRunnerFor().Status(ctx)), nil
}

// EnableCIRunner turns build jobs on. The token is used once and is in no answer.
func (s *AgentService) EnableCIRunner(ctx context.Context, req *pb.EnableCIRunnerRequest) (*pb.CIRunnerStatus, error) {
	ciMu.Lock()
	defer ciMu.Unlock()
	c := ciRunnerFor()
	if err := c.Enable(ctx, CIRunnerParams{GitURL: req.GetGitUrl(), Token: req.GetToken(), Name: req.GetName(), Labels: req.GetLabels()}); err != nil {
		return nil, ciRPCError(err)
	}
	return ciStatusToProto(c.Status(ctx)), nil
}

// DisableCIRunner turns build jobs off and takes the runner, its registration and the network rules away.
func (s *AgentService) DisableCIRunner(ctx context.Context, _ *pb.DisableCIRunnerRequest) (*pb.CIRunnerStatus, error) {
	ciMu.Lock()
	defer ciMu.Unlock()
	c := ciRunnerFor()
	if err := c.Disable(ctx); err != nil {
		return nil, status.Error(codes.Internal, "turning build jobs off did not finish: "+err.Error())
	}
	return ciStatusToProto(c.Status(ctx)), nil
}
