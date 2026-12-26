package controller

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// NewSecretsCommand builds `secrets`, the commands for the secrets the controller keeps sealed in its database.
func NewSecretsCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "secrets",
		Short: "Manage the secrets sealed in the controller's database",
		Long: `Agent tokens, K3s join tokens and kubeconfigs are stored sealed with a key in
secrets.key next to the database. A copy of the database alone does not reveal them; a
copy of the whole data folder does. Run these with the controller stopped.`,
	}
	var yes, understand bool
	unseal := &cobra.Command{
		Use:   "unseal",
		Short: "Write every sealed secret back as plain text (for going back to an older build)",
		Long: `Opens every sealed secret with the key and stores it in plain text again. Builds
from before sealing cannot read sealed secrets, so run this before going back to one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !yes {
				return errors.New("this stores the secrets in plain text again: stop the controller, then run again with --yes")
			}
			cfg, db, err := openForSecrets()
			if err != nil {
				return err
			}
			defer db.Close()
			if cfg.Fleet.Replication.Enabled {
				secret, serr := checkFleetSecret(cfg.Fleet.SecretFile)
				if serr != nil {
					return serr
				}
				if serr := useRecordKey(secret); serr != nil {
					return serr
				}
			}
			n, err := unsealStored(db.DB(), sealingKeyPath(cfg))
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Opened %d sealed values. They are plain text in the database again; the controller seals them at its next start unless you go back to an older build.\n", n)
			return nil
		},
	}
	unseal.Flags().BoolVar(&yes, "yes", false, "confirm")
	del := &cobra.Command{
		Use:   "delete-copies",
		Short: "Delete the database copies made before the secrets were sealed",
		Long:  "The copy taken before the first sealing holds the secrets in plain text. It is removed after 14 days; this removes it now.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configFile)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			n, err := deleteCopies(cfg.App.DataDir)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted %d database copies.\n", n)
			return nil
		},
	}
	reset := &cobra.Command{
		Use:   "reset",
		Short: "Start over after the key was lost for good: blank every sealed secret, keep every row",
		Long: `Use this only when secrets.key is gone and cannot be put back. Sealed secrets
cannot be read without it, so this blanks them (every node, cluster and request row is kept),
moves any old key file aside, and lets the controller make a new key at its next start.
Afterwards each node must be enrolled again with Replace to get a new agent token.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !understand {
				return errors.New("this blanks every sealed secret for good: run again with --i-understand")
			}
			cfg, db, err := openForSecrets()
			if err != nil {
				return err
			}
			defer db.Close()
			backup, err := databaseCopy(db, cfg.App.DataDir, "pre-reset", time.Now())
			if err != nil {
				return err
			}
			n, err := resetSealed(db.DB(), sealingKeyPath(cfg), time.Now())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Blanked %d sealed values (the database copy %s was taken first). Start the controller, then enrol each node again with Replace.\n", n, backup)
			return nil
		},
	}
	reset.Flags().BoolVar(&understand, "i-understand", false, "confirm")
	root.AddCommand(unseal, del, reset)
	return root
}

func openForSecrets() (*config.Config, *storage.Database, error) {
	log, err := setupLogger()
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		return nil, nil, fmt.Errorf("load config: %w", err)
	}
	db, err := storage.New(&cfg.Database, log)
	if err != nil {
		return nil, nil, fmt.Errorf("open the database: %w", err)
	}
	return cfg, db, nil
}
