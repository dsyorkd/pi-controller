package replicated

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/raft"
	boltdb "github.com/hashicorp/raft-boltdb/v2"
	bolt "go.etcd.io/bbolt"
)

// recoverLockWait is how long Recover waits for the log, which a running
// controller holds, before it says the controller is still running.
var recoverLockWait = 2 * time.Second

// Recover rewrites the Raft membership in dataDir so that this node, and only
// this node, is a voter. It is for a fleet that has lost its quorum for good, for
// example two of three nodes destroyed, where no leader can ever be elected
// again. The node keeps its data. The other nodes still hold the old group and
// must be wiped and joined again afterwards.
//
// The controller must be stopped: it holds the log, and Recover fails instead of
// waiting. store is this node's own shared-record store (the same one the
// controller uses): the log is replayed into it, as on any start, so what it
// holds ends up matching the log, and the new snapshot taken at the end is its
// current state.
func Recover(dataDir, id, addr string, store Store) error {
	if dataDir == "" || id == "" || addr == "" || store == nil {
		return errors.New("replicated: data dir, id, address and a store are required")
	}
	if err := validAddr(addr); err != nil {
		return err
	}
	// Opening the log creates it, which would make an empty folder look like a
	// node that has already started, so look first.
	if _, err := os.Stat(filepath.Join(dataDir, "raft.db")); err != nil {
		return errors.New("replicated: there is no Raft state here to recover")
	}
	logs, err := boltdb.New(boltdb.Options{
		Path:        filepath.Join(dataDir, "raft.db"),
		BoltOptions: &bolt.Options{Timeout: recoverLockWait},
	})
	if err != nil {
		return fmt.Errorf("replicated: open the log (is the controller still running? stop it first): %w", err)
	}
	defer logs.Close()
	snaps, err := raft.NewFileSnapshotStore(dataDir, 2, io.Discard)
	if err != nil {
		return err
	}
	has, err := raft.HasExistingState(logs, logs, snaps)
	if err != nil {
		return err
	}
	if !has {
		return errors.New("replicated: there is no Raft state here to recover")
	}
	rc := raft.DefaultConfig()
	rc.LocalID = raft.ServerID(id)
	rc.LogOutput = io.Discard
	_, transport := raft.NewInmemTransport(raft.ServerAddress(addr))
	conf := raft.Configuration{Servers: []raft.Server{{ID: rc.LocalID, Suffrage: raft.Voter, Address: raft.ServerAddress(addr)}}}
	return raft.RecoverCluster(rc, &fsm{store: store}, logs, logs, snaps, transport, conf)
}
