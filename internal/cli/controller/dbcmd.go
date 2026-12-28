package controller

import (
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// NewDBCommand builds `db`: finding and repairing rows that point at rows that
// no longer exist, which keep the database's foreign keys switched off.
func NewDBCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "db",
		Short: "Check and repair the controller's database",
	}
	root.AddCommand(newDBCheckCommand(), newDBRepairCommand())
	return root
}

func newDBCheckCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "List rows that point at rows that no longer exist (read-only)",
		Long: `Lists every row whose link to another row is broken: the table, the column, how many
rows and the first few row numbers. It never prints what the rows contain.

It opens the database read-only, so it is safe while the controller is running.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			findings, err := storage.CheckDatabaseFile(cmd.Context(), cfg.Database.Path)
			if err != nil {
				return err
			}
			if len(findings) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No broken links. Foreign keys are switched on at the controller's next start.")
				return nil
			}
			printFindings(cmd.OutOrStdout(), findings)
			return fmt.Errorf("found broken links in %d place(s); `pi db repair` shows what it would do", len(findings))
		},
	}
}

func newDBRepairCommand() *cobra.Command {
	var apply bool
	cmd := &cobra.Command{
		Use:   "repair",
		Short: "Fix rows that point at rows that no longer exist (shows the plan unless --apply)",
		Long: `Does what the database's own rules say for a row whose parent is gone: a node whose
cluster is gone loses its cluster link; a GPIO device whose node is gone, and a reading whose device is
gone, are deleted. Without --apply it only prints what it would do.

With --apply it first copies the database to <data_dir>/backups (private to its owner, written as one
complete file that includes everything still in the write-ahead log, and checked against the original).
Then it makes every change in one transaction, checks again, and rolls everything back if any broken link
is left. If anything cannot be repaired this way, or the table or link is not one this build knows,
it reports it and changes nothing.

Run it with the controller stopped. It refuses to apply while something is listening on the
controller's address, and on a node that takes part in a fleet, where the records are shared and must
not be edited locally.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if apply {
				if err := mayRepair(cfg); err != nil {
					return err
				}
			}
			backup := ""
			if apply {
				backup, err = storage.BackupPath(filepath.Join(cfg.App.DataDir, "backups"), "pre-repair", time.Now())
				if err != nil {
					return err
				}
			}
			rep, err := storage.RepairDatabaseFile(cmd.Context(), cfg.Database.Path, backup, apply)
			out := cmd.OutOrStdout()
			if rep != nil {
				printRepair(out, rep, apply)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "make the changes (without it, only print the plan)")
	return cmd
}

// mayRepair refuses a repair that could clash with a running controller or with
// shared fleet records.
func mayRepair(cfg *config.Config) error {
	if cfg.Fleet.Replication.Enabled {
		return errors.New("this node takes part in a fleet: its records are shared, so editing them here would make this node differ from the others. Nothing was changed")
	}
	addr := cfg.API.GetAddress()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("something is already listening on %s, so the controller looks like it is running: stop it first, then run this again. Nothing was changed", addr)
	}
	return l.Close()
}

func printFindings(w io.Writer, findings []storage.FKFinding) {
	for _, f := range findings {
		fmt.Fprintf(w, "%s.%s -> %s: %d row(s), first row numbers %v\n",
			storage.PlainText(f.Table), storage.PlainText(f.Column), storage.PlainText(f.Parent), f.Count, f.RowIDs)
		fmt.Fprintf(w, "  %s\n", describeAction(f))
		for _, r := range f.Rows {
			fmt.Fprintf(w, "    - %s\n", storage.PlainText(r)) // already plain; stays safe if a caller builds a finding by hand
		}
		if f.Count > len(f.RowIDs) {
			fmt.Fprintf(w, "    ... and %d more\n", f.Count-len(f.RowIDs))
		}
	}
}

func describeAction(f storage.FKFinding) string {
	if !f.Repairable {
		return "not repaired by this build: " + f.Why
	}
	switch f.Action {
	case storage.FKSetNull:
		return fmt.Sprintf("repair: empty %s on these rows", f.Column)
	case storage.FKDelete:
		return "repair: delete these rows"
	default:
		return "not repaired by this build"
	}
}

func printRepair(w io.Writer, rep *storage.RepairReport, apply bool) {
	if len(rep.Before) == 0 {
		fmt.Fprintln(w, "No broken links. Nothing to repair.")
		return
	}
	printFindings(w, rep.Before)
	switch {
	case rep.Blocked:
		fmt.Fprintln(w, "\nAt least one link cannot be repaired by this build, so nothing was changed.")
	case !apply:
		fmt.Fprintln(w, "\nNothing was changed. Stop the controller and run again with --apply to make these changes.")
	case rep.Applied:
		fmt.Fprintf(w, "\nRepaired. A checked copy of the database from before is at %s (private to its owner).\n", rep.Backup)
		for k, n := range rep.Changed {
			fmt.Fprintf(w, "  %s: %d row(s) changed\n", k, n)
		}
		fmt.Fprintln(w, "Foreign keys switch on by themselves at the controller's next start, because it checks for broken links then.")
	}
}
