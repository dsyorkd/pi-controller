package controller

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// NewRecoverCommand builds `fleet recover`, which makes this node a fleet of one
// when the others are lost for good.
func NewRecoverCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "Make this node a fleet of one after the other voters are lost for good",
		Long: `Use this only when most of the fleet's voting nodes are gone and cannot come
back, so no leader can be elected and nothing can be written. Run it on the
surviving node with the controller stopped.

The node keeps everything the fleet had agreed. It first backs up its database,
then rewrites its Raft membership so that it is the only voter. Start the
controller again afterwards. Every other node still remembers the old group:
wipe its Raft folder, remove its discard-local.used file if there is one, set
fleet.replication.discard_local on it, enrol it again, and admit it from this
node.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !yes {
				return errors.New("this changes the fleet's membership for good: stop the controller on this node, then run again with --yes")
			}
			log, err := setupLogger()
			if err != nil {
				return err
			}
			cfg, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			db, err := storage.New(&cfg.Database, log)
			if err != nil {
				return fmt.Errorf("open the database: %w", err)
			}
			defer db.Close()
			backup, err := recoverFleet(cfg, db, time.Now())
			if err != nil {
				return err
			}
			id, _, _, _ := replicationIdentity(cfg)
			fmt.Fprint(cmd.OutOrStdout(), recoveredMessage(id, backup))
			if advice := holderAdvice(cfg, db); advice != "" {
				fmt.Fprintln(cmd.OutOrStdout(), advice)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm that the other voters are lost for good")
	return cmd
}

// recoverFleet backs up the database and rewrites this node's Raft membership.
// Nothing is changed if the backup cannot be made.
func recoverFleet(cfg *config.Config, db *storage.Database, now time.Time) (string, error) {
	if !cfg.Fleet.Replication.Enabled {
		return "", errors.New("replication is not enabled in this node's config, so there is no fleet to recover")
	}
	id, addr, dir, err := replicationIdentity(cfg)
	if err != nil {
		return "", err
	}
	if !hasRaftState(dir) {
		return "", fmt.Errorf("there is no Raft state in %s: this node has never been part of a fleet", dir)
	}
	backup, err := backupBeforeFleet(db, cfg.App.DataDir, now)
	if err != nil {
		return "", fmt.Errorf("nothing was changed: %w", err)
	}
	if err := replicated.Recover(dir, id, addr, replicated.NewMultiStore(db.DB())); err != nil {
		return backup, err
	}
	return backup, nil
}

// holderAdvice says what the fleet's root key needs after a recovery. A node that
// is not a holder cannot sign, and if the holders were the nodes that were lost,
// nothing in the fleet can be signed until a holder is restored or a new root is made.
func holderAdvice(cfg *config.Config, db *storage.Database) string {
	if !cfg.Fleet.Replication.CAHolderKeys {
		return ""
	}
	svc := services.NewCAService(db, cfg.App.DataDir)
	id, _, _, err := replicationIdentity(cfg)
	if err != nil {
		return ""
	}
	r := svc.HolderReportFor(id, filepath.Join(cfg.App.DataDir, "ca-holder"))
	if !r.HolderKeys || r.ThisIsHolder {
		return ""
	}
	return fmt.Sprintf("This node does not hold the fleet's root key (holders: %v). If those nodes are lost for good, restore a holder's CA directory and holder key from a backup on this node, "+
		"or the fleet has to be given a new root: see docs/fleet.md, \"Who holds the fleet's root key\".", r.Holders)
}

// recoveredMessage is what `pi fleet recover` says when it is done. It names the
// node id because a node that starts under another id is not in the fleet it was
// recovered into and never elects itself.
func recoveredMessage(id, backup string) string {
	return fmt.Sprintf("This node (id %q) is now a fleet of one. The database was backed up to %s.\n"+
		"Start the controller as the same node: run it with this id (fleet.replication.node_id, or the same host name). "+
		"A node that starts under another id is not part of the fleet and never elects itself.\n"+
		"Other nodes must be wiped and joined again (see `pi fleet recover --help`).\n", id, backup)
}
