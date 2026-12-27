package controller

import (
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/spf13/cobra"
)

const holdersPath = "/api/v1/fleet/ca/holders"

// holderReportView is the part of the holder report the commands print.
type holderReportView struct {
	Holders  []string `json:"holders"`
	Warnings []string `json:"warnings"`
}

func printHolderChange(cmd *cobra.Command, r holderReportView) {
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "Holders of the fleet's root key: %s\n", strings.Join(r.Holders, ", "))
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", warn)
	}
}

// newHolderAddCommand seals the root key to another node. It has to be run against a node that holds the root.
func newHolderAddCommand() *cobra.Command {
	var f secretFlags
	var fingerprint string
	c := &cobra.Command{
		Use:   "add <node id> --fingerprint <fingerprint>",
		Short: "Let another node hold the fleet's root key (admin sign-in; run it against a holder)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fingerprint == "" {
				return fmt.Errorf("--fingerprint is required: read it on that node with `fleet holders`")
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var r holderReportView
			if err := a.do(cmd.Context(), http.MethodPost, holdersPath, map[string]string{"id": args[0], "fingerprint": fingerprint}, &r); err != nil {
				return err
			}
			printHolderChange(cmd, r)
			return nil
		},
	}
	f.add(c)
	c.Flags().StringVar(&fingerprint, "fingerprint", "", "the holder key fingerprint as that node shows it")
	return c
}

// newHolderRemoveCommand takes a node's sealed copy of the root key away.
func newHolderRemoveCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   "remove <node id>",
		Short: "Take a node's copy of the fleet's root key away (admin sign-in; the last holder cannot be removed)",
		Long: `Deletes the copy sealed to that node. A node that already held the key keeps what it opened: if it was lost or
taken over, the root has to be replaced as well (see ` + "`fleet remove --compromised`" + `).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var r holderReportView
			if err := a.do(cmd.Context(), http.MethodDelete, holdersPath+"/"+neturl.PathEscape(args[0]), nil, &r); err != nil {
				return err
			}
			printHolderChange(cmd, r)
			return nil
		},
	}
	f.add(c)
	return c
}
