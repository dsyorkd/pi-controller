package agent

import (
	"context"
	"errors"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// AgentService implements the complete PiAgent gRPC service
// It combines GPIO and metrics functionality
type AgentService struct {
	pb.UnimplementedPiAgentServiceServer
	gpio    *GPIOService
	metrics *MetricsService
	k3s     *K3sManager
	apps    *AppManager
	logger  logger.Interface
}

// NewAgentService creates a new complete agent service
func NewAgentService(logger logger.Interface) (*AgentService, error) {
	gpio, err := NewGPIOService(logger)
	if err != nil {
		return nil, err
	}

	metrics := NewMetricsService(logger)

	return &AgentService{
		gpio:    gpio,
		metrics: metrics,
		k3s:     NewK3sManager(logger),
		apps:    NewAppManager(logger),
		logger:  logger.WithField("component", "agent-service"),
	}, nil
}

// Initialize initializes all services
func (s *AgentService) Initialize(ctx context.Context) error {
	return s.gpio.Initialize(ctx)
}

// Close shuts down all services
func (s *AgentService) Close() error {
	return s.gpio.Close()
}

// IsReady returns true if the service is ready to accept requests
func (s *AgentService) IsReady() bool {
	return s.gpio.controller.IsAvailable()
}

// GPIO-related methods - delegate to GPIO service

func (s *AgentService) ConfigureGPIOPin(ctx context.Context, req *pb.ConfigureGPIOPinRequest) (*pb.ConfigureGPIOPinResponse, error) {
	return s.gpio.ConfigureGPIOPin(ctx, req)
}

func (s *AgentService) ReadGPIOPin(ctx context.Context, req *pb.ReadGPIOPinRequest) (*pb.ReadGPIOPinResponse, error) {
	return s.gpio.ReadGPIOPin(ctx, req)
}

func (s *AgentService) WriteGPIOPin(ctx context.Context, req *pb.WriteGPIOPinRequest) (*pb.WriteGPIOPinResponse, error) {
	return s.gpio.WriteGPIOPin(ctx, req)
}

func (s *AgentService) SetGPIOPWM(ctx context.Context, req *pb.SetGPIOPWMRequest) (*pb.SetGPIOPWMResponse, error) {
	return s.gpio.SetGPIOPWM(ctx, req)
}

func (s *AgentService) ListConfiguredPins(ctx context.Context, req *pb.ListConfiguredPinsRequest) (*pb.ListConfiguredPinsResponse, error) {
	return s.gpio.ListConfiguredPins(ctx, req)
}

func (s *AgentService) AgentHealth(ctx context.Context, req *pb.AgentHealthRequest) (*pb.AgentHealthResponse, error) {
	return s.gpio.AgentHealth(ctx, req)
}

func (s *AgentService) GetSystemInfo(ctx context.Context, req *pb.GetSystemInfoRequest) (*pb.GetSystemInfoResponse, error) {
	return s.gpio.GetSystemInfo(ctx, req)
}

// Metrics-related methods - delegate to metrics service

func (s *AgentService) GetSystemMetrics(ctx context.Context, req *pb.GetSystemMetricsRequest) (*pb.GetSystemMetricsResponse, error) {
	return s.metrics.GetSystemMetrics(ctx, req)
}

func (s *AgentService) StreamSystemMetrics(req *pb.StreamSystemMetricsRequest, stream pb.PiAgentService_StreamSystemMetricsServer) error {
	return s.metrics.StreamSystemMetrics(req, stream)
}

// K3s lifecycle - delegate to the K3s manager

func (s *AgentService) InstallK3S(ctx context.Context, req *pb.InstallK3SRequest) (*pb.InstallK3SResponse, error) {
	if err := s.k3s.Install(req); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &pb.InstallK3SResponse{Accepted: true, Message: "install started"}, nil
}

func (s *AgentService) UninstallK3S(ctx context.Context, req *pb.UninstallK3SRequest) (*pb.UninstallK3SResponse, error) {
	if err := s.k3s.Uninstall(); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &pb.UninstallK3SResponse{Accepted: true, Message: "uninstall started"}, nil
}

func (s *AgentService) GetK3SStatus(ctx context.Context, req *pb.GetK3SStatusRequest) (*pb.GetK3SStatusResponse, error) {
	return s.k3s.Status(ctx, req.IncludeCredentials), nil
}

// GetEtcdHealth asks this server's own etcd member how it is.
func (s *AgentService) GetEtcdHealth(ctx context.Context, _ *pb.GetEtcdHealthRequest) (*pb.EtcdHealth, error) {
	c := &etcdChecker{paths: DefaultEtcdPaths(), isServer: func() bool {
		return s.k3s.Status(ctx, false).GetRole() == pb.K3SRole_K3S_ROLE_SERVER
	}}
	return c.Check(ctx), nil
}

// k3sUpgrade runs one K3s upgrade step at a time on this node.
var k3sUpgradeMu sync.Mutex

func k3sUpgradeStep(run func(u *K3sUpgrader) error) error {
	end, err := beginInstaller()
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	defer end()
	k3sUpgradeMu.Lock()
	defer k3sUpgradeMu.Unlock()
	if err := run(newK3sUpgrader()); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}

// SaveK3SRestorePoint saves the running K3s binary and datastore.
func (s *AgentService) SaveK3SRestorePoint(ctx context.Context, req *pb.SaveK3SRestorePointRequest) (*pb.K3SRestorePoint, error) {
	var rp *K3sRestore
	err := k3sUpgradeStep(func(u *K3sUpgrader) (err error) { rp, err = u.Save(ctx, req.GetRestoreId()); return })
	if err != nil {
		return nil, err
	}
	return &pb.K3SRestorePoint{Version: rp.Version, Snapshot: rp.Snapshot}, nil
}

// UpgradeK3S swaps in a K3s release and restarts the service.
func (s *AgentService) UpgradeK3S(ctx context.Context, req *pb.UpgradeK3SRequest) (*pb.UpgradeK3SResponse, error) {
	err := k3sUpgradeStep(func(u *K3sUpgrader) error { return u.Upgrade(ctx, req.GetVersion()) })
	if err != nil {
		return nil, err
	}
	return &pb.UpgradeK3SResponse{}, nil
}

// RollbackK3S puts the saved K3s binary back and restarts the service.
func (s *AgentService) RollbackK3S(ctx context.Context, req *pb.RollbackK3SRequest) (*pb.RollbackK3SResponse, error) {
	err := k3sUpgradeStep(func(u *K3sUpgrader) error { return u.Rollback(ctx, req.GetRestoreId()) })
	if err != nil {
		return nil, err
	}
	return &pb.RollbackK3SResponse{}, nil
}

// RestoreK3SDatastore runs one step of putting the saved datastore back.
func (s *AgentService) RestoreK3SDatastore(ctx context.Context, req *pb.RestoreK3SDatastoreRequest) (*pb.RestoreK3SDatastoreResponse, error) {
	var info *K3sDatastoreInfo
	err := k3sUpgradeStep(func(u *K3sUpgrader) (err error) {
		info, err = u.RestoreDatastore(ctx, req.GetRestoreId(), req.GetStep())
		return
	})
	if err != nil {
		return nil, err
	}
	return &pb.RestoreK3SDatastoreResponse{Version: info.Version, Snapshot: info.Snapshot, SnapshotUnix: info.SnapshotUnix}, nil
}

// PinK3SRestorePoint keeps a K3s restore point from being cleaned up.
func (s *AgentService) PinK3SRestorePoint(_ context.Context, req *pb.PinK3SRestorePointRequest) (*pb.K3SRestorePoint, error) {
	var rp *K3sRestore
	err := k3sUpgradeStep(func(u *K3sUpgrader) (err error) { rp, err = u.Pin(req.GetRestoreId(), req.GetHolder()); return })
	if err != nil {
		return nil, err
	}
	return &pb.K3SRestorePoint{Version: rp.Version, Snapshot: rp.Snapshot}, nil
}

// UnpinK3SRestorePoint lets a K3s restore point be cleaned up again.
func (s *AgentService) UnpinK3SRestorePoint(_ context.Context, req *pb.UnpinK3SRestorePointRequest) (*pb.K3SRestorePoint, error) {
	var rp *K3sRestore
	err := k3sUpgradeStep(func(u *K3sUpgrader) (err error) { rp, err = u.Unpin(req.GetRestoreId()); return })
	if err != nil {
		return nil, err
	}
	return &pb.K3SRestorePoint{Version: rp.Version, Snapshot: rp.Snapshot}, nil
}

// Apps - delegate to the app manager

func appError(err error) error {
	var invalid invalidAppError
	if errors.As(err, &invalid) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Error(codes.FailedPrecondition, err.Error())
}

func (s *AgentService) DeployApp(ctx context.Context, req *pb.DeployAppRequest) (*pb.DeployAppResponse, error) {
	if err := s.apps.Deploy(req); err != nil {
		return nil, appError(err)
	}
	return &pb.DeployAppResponse{Accepted: true, Message: "deploy started"}, nil
}

func (s *AgentService) RemoveApp(ctx context.Context, req *pb.RemoveAppRequest) (*pb.RemoveAppResponse, error) {
	if err := s.apps.Remove(req); err != nil {
		return nil, appError(err)
	}
	return &pb.RemoveAppResponse{Accepted: true, Message: "remove started"}, nil
}

func (s *AgentService) GetAppStatus(ctx context.Context, req *pb.GetAppStatusRequest) (*pb.GetAppStatusResponse, error) {
	resp, err := s.apps.Status(ctx, req.App)
	if err != nil {
		return nil, appError(err)
	}
	return resp, nil
}
