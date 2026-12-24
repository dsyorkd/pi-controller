package controller

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/fleetsecret"
)

// NewSecretCommand builds `fleet secret`, which writes a new random fleet
// secret file readable only by its owner.
func NewSecretCommand() *cobra.Command {
	return &cobra.Command{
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
}
