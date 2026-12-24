// Package agentcmd is the node-agent command: the per-node gRPC server for
// GPIO and metrics, and the join flow.
package agentcmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/agentauth"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/grpc/client"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

// SetBuildInfo records the version details shown in logs and `version`.
func SetBuildInfo(v, c, d string) { version, commit, date = v, c, d }

// Command returns the standalone pi-agent command.
func Command() *cobra.Command { return rootCmd }

// Options are the settings shared with the combined `pi` binary.
type Options struct {
	ConfigFile    string
	LogLevel      string
	LogFormat     string
	ServerAddress string
	NodeID        string
}

// Run starts the agent with the given options and blocks until it is stopped.
func Run(o Options, cmd *cobra.Command, args []string) error {
	configFile, logLevel, logFormat = o.ConfigFile, o.LogLevel, o.LogFormat
	serverAddress, nodeID = o.ServerAddress, o.NodeID
	return runAgent(cmd, args)
}

var rootCmd = &cobra.Command{
	Use:   "pi-agent",
	Short: "Pi Agent - Node-level agent for Pi Controller",
	Long: `Pi Agent runs on individual Raspberry Pi nodes and provides local GPIO access,
system monitoring, and communication with the Pi Controller master server.`,
	RunE: runAgent,
}

var (
	configFile    string
	logLevel      string
	logFormat     string
	serverAddress string
	nodeID        string
)

func init() {
	rootCmd.Flags().StringVarP(&configFile, "config", "c", "", "config file path")
	rootCmd.Flags().StringVar(&logLevel, "log-level", "info", "log level (debug, info, warn, error)")
	rootCmd.Flags().StringVar(&logFormat, "log-format", "json", "log format (json, text)")
	rootCmd.Flags().StringVar(&serverAddress, "server", "", "Pi Controller server address")
	rootCmd.Flags().StringVar(&nodeID, "node-id", "", "unique node identifier")

	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(NewJoinCommand())
	rootCmd.AddCommand(NewDiscoverCommand())
	rootCmd.AddCommand(NewCACommand())
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("Pi Agent %s\n", version)
		fmt.Printf("Commit: %s\n", commit)
		fmt.Printf("Built: %s\n", date)
	},
}

func runAgent(cmd *cobra.Command, args []string) error {
	// Setup structured logger
	structuredLogger, err := setupStructuredLogger()
	if err != nil {
		return fmt.Errorf("failed to setup logger: %w", err)
	}

	structuredLogger.WithFields(map[string]interface{}{
		"version": version,
		"commit":  commit,
		"date":    date,
	}).Info("Starting Pi Agent")

	// Load configuration
	cfg, err := config.Load(configFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	structuredLogger.Info("Configuration loaded")

	// Override configuration with command-line flags
	if serverAddress != "" {
		cfg.GRPCClient.ServerAddress = serverAddress
	}
	if nodeID != "" {
		cfg.GRPCClient.NodeID = nodeID
	}

	// Create gRPC client configuration
	grpcConfig, err := client.ConfigFromYAML(cfg.GRPCClient)
	if err != nil {
		return fmt.Errorf("invalid gRPC client config: %w", err)
	}

	// Validate the configuration
	if err := client.ValidateConfig(grpcConfig); err != nil {
		return fmt.Errorf("gRPC client config validation failed: %w", err)
	}

	// Create gRPC client
	grpcClient, err := client.NewClient(grpcConfig, structuredLogger)
	if err != nil {
		return fmt.Errorf("failed to create gRPC client: %w", err)
	}

	// Collect node information
	nodeInfo, err := client.CollectNodeInfo(cfg.GRPCClient.NodeID, cfg.GRPCClient.NodeName)
	if err != nil {
		structuredLogger.WithError(err).Warn("Failed to collect node info, using defaults")
		nodeInfo = &client.NodeInfo{
			ID:   cfg.GRPCClient.NodeID,
			Name: cfg.GRPCClient.NodeName,
		}
	}

	// Set node info in client
	grpcClient.SetNodeInfo(nodeInfo)

	structuredLogger.WithFields(map[string]interface{}{
		"node_id":      nodeInfo.ID,
		"node_name":    nodeInfo.Name,
		"ip_address":   nodeInfo.IPAddress,
		"mac_address":  nodeInfo.MACAddress,
		"architecture": nodeInfo.Architecture,
		"model":        nodeInfo.Model,
		"cpu_cores":    nodeInfo.CPUCores,
	}).Info("Node information collected")

	// Show up in the fleet's membership list when it is on.
	leaveFleet, err := startAgentGossip(cfg, structuredLogger)
	if err != nil {
		structuredLogger.WithError(err).Warn("Could not join the fleet's membership list; the agent runs without it")
		leaveFleet = func() {}
	}
	defer leaveFleet()

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Setup graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start gRPC client (this will connect and begin heartbeat). The control
	// plane dials the agent, not the other way round, so a connection that
	// fails here (for example to a TLS control plane) must not stop the agent.
	go func() {
		if err := grpcClient.Start(ctx); err != nil {
			structuredLogger.WithError(err).Warn("Could not connect to the control plane; no heartbeat will be sent")
		}
	}()

	// Nodes enroll with 'pi-agent join', which issues the agent token; the
	// agent no longer registers itself over the (now authenticated) gRPC API.

	// Start GPIO gRPC server if enabled
	var agentServer *agent.Server
	if cfg.AgentServer.EnableGPIO {
		token, terr := agentauth.LoadToken(cfg.AgentServer.AuthTokenFile)
		if terr != nil {
			return terr
		}
		agentConfig := &agent.Config{
			Address:     cfg.AgentServer.Address,
			Port:        cfg.AgentServer.Port,
			Token:       token,
			TLSCertFile: cfg.AgentServer.TLSCertFile,
			TLSKeyFile:  cfg.AgentServer.TLSKeyFile,
			TLSDir:      filepath.Dir(cfg.AgentServer.AuthTokenFile),
		}

		agentServer, err = agent.NewServer(agentConfig, structuredLogger)
		if err != nil {
			structuredLogger.WithError(err).Error("Failed to create agent server")
			return fmt.Errorf("failed to create agent server: %w", err)
		}

		if err := agentServer.Initialize(ctx); err != nil {
			structuredLogger.WithError(err).Error("Failed to initialize agent server")
			return fmt.Errorf("failed to initialize agent server: %w", err)
		}

		if err := agentServer.Start(ctx); err != nil {
			structuredLogger.WithError(err).Error("Failed to start agent server")
			return fmt.Errorf("failed to start agent server: %w", err)
		}

		structuredLogger.WithField("address", agentServer.GetAddress()).Info("Agent GPIO gRPC server started")
	}

	structuredLogger.Info("Pi Agent started successfully")

	var serveErrors <-chan error // nil (blocks forever) when no server runs
	if agentServer != nil {
		serveErrors = agentServer.Errors()
	}

	// Main agent loop
	for {
		select {
		case err := <-serveErrors:
			// Nothing is listening any more; exit non-zero so systemd restarts us.
			structuredLogger.WithError(err).Error("Agent server stopped")
			// Same stop path as a signal: a running installer is waited for, not
			// killed with the process.
			if stopErr := agentServer.Stop(); stopErr != nil {
				structuredLogger.WithError(stopErr).Error("Error stopping agent server")
			}
			if stopErr := grpcClient.Stop(); stopErr != nil {
				structuredLogger.WithError(stopErr).Error("Error stopping gRPC client")
			}
			cancel()
			return fmt.Errorf("agent server stopped: %w", err)

		case sig := <-sigChan:
			structuredLogger.WithField("signal", sig).Info("Received shutdown signal")

			// Stop the agent server if it's running
			if agentServer != nil {
				if err := agentServer.Stop(); err != nil {
					structuredLogger.WithError(err).Error("Error stopping agent server")
				}
			}

			// Stop the gRPC client
			if err := grpcClient.Stop(); err != nil {
				structuredLogger.WithError(err).Error("Error stopping gRPC client")
			}

			cancel()

		case <-ctx.Done():
			structuredLogger.Info("Pi Agent shutdown complete")
			return nil
		}
	}
}

// setupStructuredLogger creates a structured logger compatible with our logger interface
func setupStructuredLogger() (logger.Interface, error) {
	loggerConfig := logger.Config{
		Level:  logLevel,
		Format: logFormat,
		Output: "stdout",
	}

	structuredLogger, err := logger.New(loggerConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create structured logger: %w", err)
	}

	return structuredLogger, nil
}

func setupLogger() *logrus.Logger {
	logger := logrus.New()

	// Set log level
	level, err := logrus.ParseLevel(logLevel)
	if err != nil {
		logger.Warnf("Invalid log level '%s', using info", logLevel)
		level = logrus.InfoLevel
	}
	logger.SetLevel(level)

	// Set log format
	switch logFormat {
	case "json":
		logger.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: time.RFC3339,
		})
	case "text":
		logger.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: time.RFC3339,
		})
	default:
		logger.Warnf("Invalid log format '%s', using json", logFormat)
		logger.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: time.RFC3339,
		})
	}

	return logger
}
