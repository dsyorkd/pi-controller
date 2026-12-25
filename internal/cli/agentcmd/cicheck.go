package agentcmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/agent"
)

// NewCICheckCommand builds `ci-check`: it checks that the network rules and cgroups that keep build jobs off the node
// are in place, exits non-zero when they are not, and with --stop-unit stops that unit first. The runner's unit runs it
// before every start, and the guard timer runs it every few seconds while the runner is up.
func NewCICheckCommand() *cobra.Command {
	var stop string
	cmd := &cobra.Command{
		Use:           "ci-check",
		Short:         "Check that build jobs on this node are kept off everything private",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := agent.NewCIGuardForThisNode().StopIfUnsafe(cmd.Context(), stop); err != nil {
				return fmt.Errorf("build jobs are not safe to run here: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&stop, "stop-unit", "", "a systemd unit to stop when the check fails")
	return cmd
}
