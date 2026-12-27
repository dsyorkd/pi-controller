package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	client "github.com/dsyorkd/pi-controller/internal/grpc/client"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// startLocalNode makes the machine serving the API a node like any other: it
// registers itself in the database and runs the node agent in this process, so
// it shows up with its health and GPIO. The returned function stops the agent.
func startLocalNode(ctx context.Context, cfg *config.Config, db *storage.Database, log logger.Interface, repl services.Replicator) (func(), error) {
	if os.Geteuid() != 0 {
		// GPIO, K3s and app installs all need root, so a non-root agent
		// looks healthy but fails the first real job.
		log.Warn("This process is not root: the node agent on this machine cannot install K3s or apps or reach GPIO. Run it as root (pi install-server sets that up)")
	}
	name, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("determine hostname: %w", err)
	}
	info, err := client.CollectNodeInfo("", name)
	if err != nil {
		return nil, fmt.Errorf("collect node info: %w", err)
	}
	join := services.NewJoinService(db, log)
	if repl != nil {
		join.SetReplicator(repl)
	}
	res, err := join.RegisterLocal(services.JoinRequest{
		Name:          name,
		IPAddress:     info.IPAddress,
		MACAddress:    info.MACAddress,
		Architecture:  info.Architecture,
		Model:         info.Model,
		SerialNumber:  info.SerialNumber,
		CPUCores:      int(info.CPUCores),
		Memory:        info.Memory,
		OSVersion:     info.OSVersion,
		KernelVersion: info.KernelVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("register local node: %w", err)
	}

	// This machine is its own agent, so its certificate is pinned directly.
	tlsDir := filepath.Join(cfg.App.DataDir, "agent")
	_, _, fp, err := agent.EnsureSelfSigned(tlsDir)
	if err != nil {
		return nil, fmt.Errorf("local agent certificate: %w", err)
	}
	pins := services.NewAgentPins(db)
	if repl != nil {
		pins.SetReplicator(repl)
	}
	if cfg.AgentServer.TLSCertFile == "" {
		if err := pins.SetPin(res.Node.ID, fp); err != nil {
			return nil, fmt.Errorf("pin the local agent certificate: %w", err)
		}
	}
	srv, err := agent.NewServer(&agent.Config{
		Address:     cfg.AgentServer.Address,
		Port:        cfg.AgentServer.Port,
		Token:       res.AgentToken,
		TLSCertFile: cfg.AgentServer.TLSCertFile,
		TLSKeyFile:  cfg.AgentServer.TLSKeyFile,
		TLSDir:      tlsDir,
	}, log)
	if err != nil {
		return nil, fmt.Errorf("create local agent: %w", err)
	}
	if err := srv.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("initialize local agent: %w", err)
	}
	if err := srv.Start(ctx); err != nil {
		return nil, fmt.Errorf("start local agent: %w", err)
	}
	log.WithField("node", name).Info("This machine is running as a node")
	return func() {
		if err := srv.Stop(); err != nil {
			log.WithError(err).Error("Error stopping local agent")
		}
	}, nil
}

// localNodeRetry is how often a node waits for the fleet before trying to
// register itself again.
var localNodeRetry = 5 * time.Second

// startLocalNodeWhenReady runs this machine as a node. Without replication it
// registers before it returns, exactly as it always has, so the node exists
// before the API and the watchers start. With replication a node that has joined
// the fleet's log but is not admitted yet has no leader to register through, so
// instead of giving up for good it tries again in the background until the fleet
// answers. The returned function stops the retry and the local agent.
func startLocalNodeWhenReady(ctx context.Context, cfg *config.Config, db *storage.Database, log logger.Interface, repl services.Replicator) func() {
	start := func() (func(), error) { return startLocalNode(ctx, cfg, db, log, repl) }
	if repl == nil {
		stop, err := start()
		if err != nil {
			// Not fatal: the API still works, this machine just is not a node.
			log.WithError(err).Warn("Could not run this machine as a node")
			return func() {}
		}
		return stop
	}
	return retryLocalNode(ctx, start, localNodeRetry, log)
}

// retryLocalNode calls start until it works, only while the failure is that the
// fleet has no leader. Any other failure is logged once and ends the retry.
func retryLocalNode(ctx context.Context, start func() (func(), error), every time.Duration, log logger.Interface) func() {
	ctx, cancel := context.WithCancel(ctx)
	var stop func()
	done := make(chan struct{})
	go func() {
		defer close(done)
		warned := false
		for {
			s, err := start()
			if err == nil {
				stop = s
				return
			}
			var nl replicated.ErrNotLeader
			if !errors.As(err, &nl) || nl.Leader != "" {
				log.WithError(err).Warn("Could not run this machine as a node")
				return
			}
			if !warned {
				log.Info("Waiting for the fleet to admit this node before registering it")
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
	return func() {
		cancel()
		<-done
		if stop != nil {
			stop()
			stop = nil
		}
	}
}

// gossipName is the name this member uses in gossip. It is the member's id in the replicated group when one is set, so
// that what gossip says about a member (which sealed format it reads) can be matched to the member the group lists. By
// default both are the host name.
func gossipName(cfg *config.Config) (string, error) {
	if id := cfg.Fleet.Replication.NodeID; id != "" {
		return id, nil
	}
	name, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("determine hostname: %w", err)
	}
	return name, nil
}

// startFleet joins this node to the fleet's gossip when it is enabled, trying
// the nodes already known to the database as seeds.
func startFleet(cfg *config.Config, db *storage.Database, log logger.Interface) (*fleet.Fleet, error) {
	if !cfg.Fleet.Enabled {
		return nil, nil
	}
	name, err := gossipName(cfg)
	if err != nil {
		return nil, err
	}
	var ips []string
	_ = db.DB().Model(&models.Node{}).Where("ip_address <> ''").Pluck("ip_address", &ips).Error
	return fleet.StartFromConfig(cfg, name, fleet.Meta{Serves: true, APIPort: cfg.API.Port, CmdVersion: replicated.CommandVersion, SealedVersion: sealed.ReadVersion}, ips, log)
}
