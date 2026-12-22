package controller

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const defaultRaftPort = 7947

// raftAddress is where this node listens for, and is reached with, Raft
// traffic: the fleet's advertised host and the replication port.
func raftAddress(cfg *config.Config) (string, error) {
	host := cfg.Fleet.AdvertiseAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return "", fmt.Errorf("fleet.advertise_addr is required for replication: it is the address other nodes reach this one at")
	}
	port := cfg.Fleet.Replication.Port
	if port == 0 {
		port = defaultRaftPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// startReplication joins this node to the fleet's shared state when it is
// enabled. The first node (bootstrap) seeds the group with the data it already
// holds. A node that joins must start empty, because its own records would
// otherwise be silently replaced by the fleet's.
func startReplication(cfg *config.Config, db *storage.Database, log logger.Interface) (*replicated.Node, error) {
	rc := cfg.Fleet.Replication
	if !rc.Enabled {
		return nil, nil
	}
	if cfg.Fleet.SecretFile == "" {
		return nil, fmt.Errorf("fleet.secret_file is required for replication: it protects the secrets the fleet shares")
	}
	addr, err := raftAddress(cfg)
	if err != nil {
		return nil, err
	}
	id := rc.NodeID
	if id == "" {
		var herr error
		if id, herr = os.Hostname(); herr != nil {
			return nil, fmt.Errorf("determine hostname: %w", herr)
		}
	}
	dir := rc.DataDir
	if dir == "" {
		dir = filepath.Join(cfg.App.DataDir, "raft")
	}
	if !rc.Bootstrap && !hasRaftState(dir) {
		if err := refuseLocalData(db); err != nil {
			return nil, err
		}
	}
	tc, err := fleetTLS(cfg, id, addr)
	if err != nil {
		return nil, err
	}
	store := replicated.NewMultiStore(db.DB())
	node, err := replicated.Start(replicated.Config{ID: id, Addr: addr, DataDir: dir, Store: store, Bootstrap: rc.Bootstrap, TLS: tc})
	if err != nil {
		return nil, err
	}
	// Every node accepts forwarded writes, because leadership moves.
	fwdAddr, err := replicated.ForwardAddr(addr)
	if err != nil {
		_ = node.Close()
		return nil, err
	}
	if _, err := node.ServeForward(fwdAddr, tc); err != nil {
		_ = node.Close()
		return nil, fmt.Errorf("listen for forwarded writes: %w", err)
	}
	if node.Created() {
		if err := seedFleet(node, store); err != nil {
			_ = node.Close()
			return nil, err
		}
		log.Info("Started a new fleet and shared this node's records with it")
	}
	log.WithFields(map[string]interface{}{"address": addr, "bootstrap": rc.Bootstrap}).Info("Fleet replication is on")
	if !rc.Bootstrap && !node.IsLeader() {
		log.Info(joinHint(id, addr))
	}
	return node, nil
}

func hasRaftState(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "raft.db"))
	return err == nil
}

// refuseLocalData stops a joining node that already holds shared records.
func refuseLocalData(db *storage.Database) error {
	for _, m := range []interface{}{&models.Node{}, &models.Cluster{}, &models.User{}} {
		var n int64
		if err := db.DB().Model(m).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("this node already has nodes, clusters or users of its own; joining the fleet would replace them. " +
				"Start it with a fresh database (move the old one aside), or make it the first node with fleet.replication.bootstrap")
		}
	}
	return nil
}

// seedFleet puts everything this node already holds into the new group, so
// nodes that join later receive it.
func seedFleet(node *replicated.Node, store replicated.MultiStore) error {
	if err := node.WaitLeader(10 * time.Second); err != nil {
		return err
	}
	snap, err := store.Snapshot()
	if err != nil {
		return fmt.Errorf("read this node's records: %w", err)
	}
	return node.Apply(replicated.Command{Type: replicated.CmdImport, Value: string(snap)}, 30*time.Second)
}

// joinHint tells an operator how to admit a node that is waiting to join.
func joinHint(id, addr string) string {
	return "Admit this node from the leader: POST /api/v1/fleet/voters with {\"id\": \"" + id + "\", \"addr\": \"" + addr + "\"}"
}
