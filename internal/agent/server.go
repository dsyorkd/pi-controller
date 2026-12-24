package agent

import (
	"context"
	"fmt"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/dsyorkd/pi-controller/internal/agentauth"
	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// Server represents the Pi Agent gRPC server
type Server struct {
	address      string
	logger       logger.Interface
	server       *grpc.Server
	agentService *AgentService
	serveErr     chan error // receives the error if Serve stops on its own
}

// stopGrace is how long Stop waits for in-flight calls before cutting them off.
const stopGrace = 15 * time.Second

// Config contains server configuration
type Config struct {
	Address string `yaml:"address" mapstructure:"address"`
	Port    int    `yaml:"port" mapstructure:"port"`

	// Token is the shared secret every caller must present as a bearer
	// token. It is required: the agent controls hardware, so it refuses to
	// start without one.
	Token string `yaml:"-" mapstructure:"-"`
	// TLSCertFile and TLSKeyFile enable TLS when both are set.
	TLSCertFile string `yaml:"tls_cert_file" mapstructure:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file" mapstructure:"tls_key_file"`
	// TLSDir is where the agent keeps its own certificate when no certificate
	// files are given. TLS is always on: the agent never serves in plaintext.
	TLSDir string `yaml:"-" mapstructure:"-"`
}

// DefaultConfig returns default server configuration
func DefaultConfig() *Config {
	return &Config{
		Address: "0.0.0.0",
		Port:    9091,
	}
}

// GetAddress returns the formatted address string
func (c *Config) GetAddress() string {
	return fmt.Sprintf("%s:%d", c.Address, c.Port)
}

// NewServer creates a new Pi Agent gRPC server
func NewServer(config *Config, logger logger.Interface) (*Server, error) {
	if config == nil {
		config = DefaultConfig()
	}

	if config.Token == "" {
		return nil, fmt.Errorf("agent auth token is required (set %s or agent_server.auth_token_file)", agentauth.TokenEnvVar)
	}
	if (config.TLSCertFile == "") != (config.TLSKeyFile == "") {
		return nil, fmt.Errorf("both tls_cert_file and tls_key_file must be set to enable TLS")
	}

	// Create agent service (includes GPIO and metrics)
	agentService, err := NewAgentService(logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create agent service: %w", err)
	}
	// A change that was being applied or waiting to be confirmed when the agent
	// last stopped is rolled back, or carries on waiting for its deadline.
	StartChangeRecovery()

	// Create gRPC server with logging interceptors
	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(authUnaryInterceptor(config.Token), loggingInterceptor(logger)),
		grpc.ChainStreamInterceptor(authStreamInterceptor(config.Token), streamLoggingInterceptor(logger)),
	}
	certFile, keyFile := config.TLSCertFile, config.TLSKeyFile
	if certFile == "" {
		var err error
		certFile, keyFile, _, err = EnsureSelfSigned(config.TLSDir)
		if err != nil {
			return nil, fmt.Errorf("agent TLS certificate: %w", err)
		}
	}
	creds, err := credentials.NewServerTLSFromFile(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load agent TLS credentials: %w", err)
	}
	serverOpts = append(serverOpts, grpc.Creds(creds))
	grpcServer := grpc.NewServer(serverOpts...)

	// Register the agent service
	pb.RegisterPiAgentServiceServer(grpcServer, agentService)

	server := &Server{
		address:      config.GetAddress(),
		logger:       logger.WithField("component", "agent-server"),
		server:       grpcServer,
		serveErr:     make(chan error, 1),
		agentService: agentService,
	}

	return server, nil
}

// Initialize initializes the server and its services
func (s *Server) Initialize(ctx context.Context) error {
	s.logger.Info("Initializing Pi Agent server")

	// Initialize agent service
	if err := s.agentService.Initialize(ctx); err != nil {
		return fmt.Errorf("failed to initialize agent service: %w", err)
	}

	s.logger.Info("Pi Agent server initialized successfully")
	return nil
}

// Start starts the gRPC server
func (s *Server) Start(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.address)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", s.address, err)
	}

	if tcp, ok := listener.Addr().(*net.TCPAddr); ok {
		SetAgentPort(tcp.Port) // the firewall guard never lets this port be closed
	}
	s.logger.WithField("address", s.address).Info("Starting Pi Agent gRPC server")
	// An installer that outlived the agent (it runs in a unit of its own) is still counted, so a second one is not started.
	AdoptInstallers(execRunner{}, func(m string) { s.logger.Info(m) })

	// Start server in a goroutine so it doesn't block
	go func() {
		if err := s.server.Serve(listener); err != nil {
			s.logger.WithError(err).Error("gRPC server error")
			s.serveErr <- err // buffered; read by whoever runs the agent
		}
	}()

	return nil
}

// Errors delivers the error if the server stops serving by itself, so the agent
// can exit and be restarted instead of running on with nothing listening.
func (s *Server) Errors() <-chan error { return s.serveErr }

// Stop gracefully stops the server
func (s *Server) Stop() error {
	s.logger.Info("Shutting down Pi Agent server")

	// From here on a request to install something is refused, not started and cut off.
	refuseNewInstallers()

	// Stop gRPC server
	// A client that never finishes a call must not stop the agent from exiting.
	// Installs (K3s, apps, packages) do not run inside a call: the call starts a
	// job and returns, so cutting calls off here does not interrupt one.
	done := make(chan struct{})
	go func() {
		s.server.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopGrace):
		s.logger.Warn("Calls still running after the grace period; closing them")
		s.server.Stop()
		<-done
	}

	s.drainInstallers()

	// Close agent service
	if err := s.agentService.Close(); err != nil {
		s.logger.WithError(err).Error("Failed to close agent service")
		return err
	}

	s.logger.Info("Pi Agent server stopped successfully")
	return nil
}

// IsReady returns true if the server is ready to accept requests
func (s *Server) IsReady() bool {
	// Check if agent service is available
	return s.agentService != nil && s.agentService.IsReady()
}

// GetAddress returns the server address
func (s *Server) GetAddress() string {
	return s.address
}

// loggingInterceptor provides request logging for unary RPCs
func loggingInterceptor(logger logger.Interface) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		logger.WithField("method", info.FullMethod).Debug("Agent gRPC request started")

		resp, err := handler(ctx, req)

		if err != nil {
			logger.WithFields(map[string]interface{}{
				"method": info.FullMethod,
				"error":  err,
			}).Error("Agent gRPC request failed")
		} else {
			logger.WithField("method", info.FullMethod).Debug("Agent gRPC request completed")
		}

		return resp, err
	}
}

// streamLoggingInterceptor provides request logging for streaming RPCs
func streamLoggingInterceptor(logger logger.Interface) grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		logger.WithField("method", info.FullMethod).Debug("Agent gRPC stream started")

		err := handler(srv, ss)

		if err != nil {
			logger.WithFields(map[string]interface{}{
				"method": info.FullMethod,
				"error":  err,
			}).Error("Agent gRPC stream failed")
		} else {
			logger.WithField("method", info.FullMethod).Debug("Agent gRPC stream completed")
		}

		return err
	}
}

// drainInstallers waits for installs that are running (apt, dpkg, the K3s
// installer) instead of exiting under them, up to the same wait the installers
// themselves get. The service unit has KillMode=mixed, so systemd does not touch
// them first. It runs on every way out: a signal, and a gRPC server that died.
func (s *Server) drainInstallers() {
	refuseNewInstallers()
	if n := installersRunning(); n > 0 {
		s.logger.WithField("installers", n).Info("Waiting for running installers to finish before exiting")
		if !WaitForInstallers(killGraceDefault) {
			s.logger.Warn("Installers still running after the wait; exiting anyway")
		}
	}
}
