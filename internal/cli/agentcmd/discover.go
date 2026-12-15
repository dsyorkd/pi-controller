package agentcmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

const discoverWait = 3 * time.Second

// discoverController browses the network and returns the one control plane
// that answered, or an error saying why it cannot choose.
func discoverController(ctx context.Context) (discovery.Controller, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fmt.Println("Looking for a control plane on this network...")
	found, err := discovery.Find(ctx, discoverWait)
	if err != nil {
		return discovery.Controller{}, err
	}
	return discovery.Pick(found)
}

// NewDiscoverCommand builds the `discover` command.
func NewDiscoverCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "discover",
		Short: "List control planes announcing themselves on this network",
		Long: `Browse the local network (mDNS) for control planes and print what answers.
This only shows where a control plane might be. Verify it with --pin or
--ca-file when you join.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Println("Looking for control planes on this network...")
			found, err := discovery.Find(cmd.Context(), discoverWait)
			if err != nil {
				return err
			}
			if len(found) == 0 {
				fmt.Println("None found. Check that a control plane is running on this network, with discovery enabled.")
				return nil
			}
			for _, c := range found {
				v := ""
				if c.Version != "" {
					v = "  version " + c.Version
				}
				fmt.Printf("%s  %s%s\n", c.URL(), c.Name, v)
			}
			fmt.Println("\nJoin with: pi join --token <token> --pin <sha256//...>   (add --controller <url> to choose one)")
			return nil
		},
	}
}
