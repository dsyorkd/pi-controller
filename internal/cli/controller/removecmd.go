package controller

import (
	"fmt"
	"io"
	"net/http"
	neturl "net/url"

	"github.com/spf13/cobra"
)

// NewRemoveCommand builds `fleet remove <id>`: take a node out of the fleet and, for a node that was lost or taken
// over, print what else has to be renewed before the fleet counts as clean.
func NewRemoveCommand() *cobra.Command {
	var f secretFlags
	var compromised bool
	c := &cobra.Command{
		Use:   "remove <node id>",
		Short: "Remove a node from the fleet (admin sign-in; run it against the node that leads)",
		Long: `Revokes the node's fleet certificates and removes it from the shared-state group. That cuts it off, but does not
take back copies of anything it already held.

With --compromised (a node that was lost, stolen or taken over) the answer also lists what has to be renewed before the
fleet counts as clean, and which of those steps have no command yet.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			path := "/api/v1/fleet/voters/" + neturl.PathEscape(args[0])
			if compromised {
				path += "?compromised=true"
			}
			var out removedView
			if err := a.do(cmd.Context(), http.MethodDelete, path, nil, &out); err != nil {
				return err
			}
			printRemoved(cmd.OutOrStdout(), out)
			return nil
		},
	}
	f.add(c)
	c.Flags().BoolVar(&compromised, "compromised", false, "the node was lost, stolen or taken over: also list what has to be renewed")
	return c
}

// removedView is what the controller answers to a removal; with --compromised it lists what is left to renew.
type removedView struct {
	Removed       string `json:"removed"`
	Revoked       int    `json:"revoked_certificates"`
	NotCleanUntil []struct {
		What      string `json:"what"`
		How       string `json:"how"`
		Available bool   `json:"available"`
		Limit     string `json:"limit"`
	} `json:"not_clean_until"`
}

func printRemoved(w io.Writer, out removedView) {
	fmt.Fprintf(w, "Removed %s from the fleet and revoked %d certificate(s).\n", out.Removed, out.Revoked)
	if len(out.NotCleanUntil) == 0 {
		return
	}
	fmt.Fprintln(w, "\nThe fleet is not clean until this is done:")
	for i, s := range out.NotCleanUntil {
		switch {
		case s.How != "":
			fmt.Fprintf(w, "%d. %s\n   run: %s\n", i+1, s.What, s.How)
			if s.Limit != "" {
				fmt.Fprintf(w, "   note: %s\n", s.Limit)
			}
		case !s.Available:
			fmt.Fprintf(w, "%d. %s\n   (no command for this yet)\n", i+1, s.What)
		default:
			fmt.Fprintf(w, "%d. %s\n", i+1, s.What)
		}
	}
}
