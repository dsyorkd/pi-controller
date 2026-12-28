package controller

import (
	"fmt"
	"net/http"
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
	root.AddCommand(newSecretShowCommand(), newSecretStatusCommand(), newSecretExportCommand(), newSecretRotateCommand(), newSecretRotationCommand())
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
			fmt.Fprintln(out, "To change the secret on a running fleet use `fleet secret rotate`; to see a running change use `fleet secret rotation status`.")
			return nil
		},
	}
}

func newSecretExportCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   "export",
		Short: "Print the current fleet secret, for a node that has to be given it by hand (admin sign-in)",
		Long: `Asks the running controller for the current fleet secret and prints it, so it can be copied to a node.
It needs an admin sign-in, and each run is written to the controller's data folder (who asked, when, which
generation: never the secret) before the secret is sent.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var out struct {
				Secret string `json:"secret"`
			}
			if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/fleet/secret/export", struct{}{}, &out); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), out.Secret)
			return nil
		},
	}
	f.add(c)
	return c
}

// auditSecretExport appends one line to <data dir>/fleet-secret-audit.log before the secret is printed.
func auditSecretExport(dataDir string, g fleetsecret.Generation, at time.Time) error {
	who := "uid " + strconv.Itoa(os.Getuid())
	if u, uerr := user.Current(); uerr == nil {
		who = u.Username
	}
	return auditSecretExportBy(dataDir, g, at, who)
}

// auditSecretExportBy is auditSecretExport for a named account (a signed-in admin asking over the API).
func auditSecretExportBy(dataDir string, g fleetsecret.Generation, at time.Time, who string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "fleet-secret-audit.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // the controller's data folder
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "%s export generation=%d key_id=%s by=%s\n", at.UTC().Format(time.RFC3339), g.N, g.ID(), who); err != nil {
		_ = f.Close()
		return err
	}
	// On disk before the secret is returned: a crash after the answer must not leave an export with no line.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
