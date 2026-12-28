package controller

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// NewHoldersCommand builds `fleet holders`, which shows who holds the fleet's
// root key as this node knows it. It only reads: the controller can be running
// or stopped. Adding and removing holders is an admin action on a node that
// holds the root, through the API (POST and DELETE /api/v1/fleet/ca/holders).
func NewHoldersCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "holders",
		Short: "Show which nodes hold the fleet's root key, and this node's holder key fingerprint",
		Long: `Reads this node's copy of the fleet's records and says which nodes hold the
root key, which nodes have published a holder key and could be added, and
whether the fleet is at risk (one holder, or none).

To add a node, read the fingerprint on that node with this same command, then on
a holder run ` + "`fleet holders add <node> --fingerprint <what that node showed>`" + ` (admin
sign-in). The fingerprint is compared with the key the fleet has for the node, so
a key written in the node's place is not sealed to. ` + "`fleet holders remove <node>`" + `
takes a node's copy away; the last holder cannot be removed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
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
			return printHolders(cmd.OutOrStdout(), cfg, db)
		},
	}
	cmd.AddCommand(newHolderAddCommand(), newHolderRemoveCommand())
	return cmd
}

func printHolders(w io.Writer, cfg *config.Config, db *storage.Database) error {
	svc := services.NewCAService(db, cfg.App.DataDir)
	id := ""
	if cfg.Fleet.Replication.Enabled {
		var err error
		if id, _, _, err = replicationIdentity(cfg); err != nil {
			return err
		}
	}
	r := svc.HolderReportFor(id, filepath.Join(cfg.App.DataDir, "ca-holder"))
	if !r.HolderKeys {
		fmt.Fprintln(w, "This fleet keeps its root key sealed with the fleet secret: every serving node can sign. Holder keys are not in use.")
		return nil
	}
	fmt.Fprintf(w, "Holders of the fleet's root key: %v\n", r.Holders)
	for _, c := range r.Candidates {
		fmt.Fprintf(w, "Could be added: %s (key fingerprint %s)\n", c.ID, c.Fingerprint)
	}
	if r.ThisNode != "" {
		fmt.Fprintf(w, "This node: %s, holder: %t\n", r.ThisNode, r.ThisIsHolder)
	}
	if r.ThisFingerprint != "" {
		fmt.Fprintf(w, "This node's holder key fingerprint: %s\n", r.ThisFingerprint)
	}
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", warn)
	}
	return nil
}
