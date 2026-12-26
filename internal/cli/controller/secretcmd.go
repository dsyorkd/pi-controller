package controller

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

// NewSecretCommand builds `fleet secret`, which writes a new random fleet
// secret file readable only by its owner.
func NewSecretCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "secret <path>",
		Short: "Make a new fleet secret file (32 random bytes, mode 0600)",
		Long: `Writes a random secret to <path>, refusing to overwrite a file. Copy the same
file to every node and set fleet.secret_file to it. Replication needs at least
16 bytes and a file only its owner can read.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := fleetsecret.Generate(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s. Copy it to every node and set fleet.secret_file to it.\n", args[0])
			return nil
		},
	}
	root.AddCommand(newSecretShowCommand(), newSecretStatusCommand(), newSecretExportCommand())
	return root
}

// secretFileFromConfig is the configured fleet secret file.
func secretFileFromConfig() (string, error) {
	cfg, err := config.Load(configFile)
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	if cfg.Fleet.SecretFile == "" {
		return "", fmt.Errorf("fleet.secret_file is not set")
	}
	return cfg.Fleet.SecretFile, nil
}

// describeGenerations says which generations a member holds and which seals with. It never prints a secret.
func describeGenerations(keys *fleetsecret.Keyset) string {
	var b strings.Builder
	for i, g := range keys.Gens {
		role := "older: only opens what was sealed before"
		if i == 0 {
			role = "current: seals new data"
		}
		fmt.Fprintf(&b, "generation %d  key id %s  %s\n", g.N, g.ID(), role)
	}
	return b.String()
}

func newSecretShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show which generations of the fleet secret this node holds (never the secrets)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := secretFileFromConfig()
			if err != nil {
				return err
			}
			keys, _, err := fleetsecret.LoadKeyset(path)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), describeGenerations(keys))
			return nil
		},
	}
}

func newSecretStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say whether this node's fleet secret is good, and from where it was read",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := secretFileFromConfig()
			if err != nil {
				return err
			}
			keys, warnings, err := fleetsecret.LoadKeyset(path)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			source := path
			if keys.FromFile {
				source = fleetsecret.KeysPath(path)
			}
			fmt.Fprintf(out, "Read from %s\n%s", source, describeGenerations(keys))
			for _, w := range warnings {
				fmt.Fprintf(out, "Warning: %s\n", w)
			}
			fmt.Fprintln(out, "No rotation is running: changing the secret on a running fleet is not built yet.")
			return nil
		},
	}
}

func newSecretExportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "export",
		Short: "Print the current fleet secret, for a node that has to be given it by hand",
		Long: `Prints the current fleet secret to the terminal so it can be copied to a node. Only
whoever can read this node's secret file can run it, and each run is written to the
controller's data folder (who ran it, when, which generation: never the secret).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if cfg.Fleet.SecretFile == "" {
				return fmt.Errorf("fleet.secret_file is not set")
			}
			keys, _, err := fleetsecret.LoadKeyset(cfg.Fleet.SecretFile)
			if err != nil {
				return err
			}
			if err := auditSecretExport(cfg.App.DataDir, keys.Current(), time.Now()); err != nil {
				return fmt.Errorf("the export was not written to the audit file, so it is not done: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(keys.Current().Secret))
			return nil
		},
	}
}

// auditSecretExport appends one line to <data dir>/fleet-secret-audit.log before the secret is printed.
func auditSecretExport(dataDir string, g fleetsecret.Generation, at time.Time) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "fleet-secret-audit.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // the controller's data folder
	if err != nil {
		return err
	}
	who := "uid " + strconv.Itoa(os.Getuid())
	if u, uerr := user.Current(); uerr == nil {
		who = u.Username
	}
	if _, err := fmt.Fprintf(f, "%s export generation=%d key_id=%s by=%s\n", at.UTC().Format(time.RFC3339), g.N, g.ID(), who); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
