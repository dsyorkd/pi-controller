package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const rotationPath = "/api/v1/fleet/secret/rotation"

// rotationView is what the controller answers about a change of the fleet secret. It never holds a secret.
type rotationView struct {
	Running      bool     `json:"running"`
	Epoch        int      `json:"epoch"`
	Phase        string   `json:"phase"`
	Members      []string `json:"members"`
	Late         []string `json:"late"`
	AgeSeconds   int64    `json:"age_seconds"`
	Overdue      bool     `json:"overdue"`
	OverdueAfter string   `json:"overdue_after"`
}

func printRotation(w io.Writer, v rotationView) {
	if !v.Running {
		fmt.Fprintln(w, "No change of the fleet secret is running.")
		return
	}
	fmt.Fprintf(w, "A change of the fleet secret is running: step %q, %s old, for %s.\n",
		v.Phase, (time.Duration(v.AgeSeconds) * time.Second).Round(time.Second), strings.Join(v.Members, ", "))
	if len(v.Late) > 0 {
		fmt.Fprintf(w, "Waiting for: %s\n", strings.Join(v.Late, ", "))
	}
	if v.Overdue {
		fmt.Fprintf(w, "It has run for more than %s. Wait for the members above, or leave them out with `fleet secret rotation without <id>` (they then miss the change and have to be given the new secret by hand).\n", v.OverdueAfter)
	}
}

func splitIDs(s string) []string {
	var out []string
	for _, id := range strings.Split(s, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// newSecretRotateCommand starts a change of the fleet secret. It must be run against the node that leads the fleet.
func newSecretRotateCommand() *cobra.Command {
	var f secretFlags
	var revoke, without string
	c := &cobra.Command{
		Use:   "rotate",
		Short: "Change the fleet secret on a running fleet (admin sign-in; run it against the node that leads)",
		Long: `Starts a change of the fleet secret on the running fleet. A new secret is made, sent to each member sealed to
that member's own key, and the members switch to it in steps. Nobody has to copy a file.

--revoke lists members to cut off first: their certificates are revoked and they are removed from the group, and
nothing is sent to anyone until every other member has confirmed it. Use it when a node is lost or stolen. After a
theft the fleet is not clean until the root of the fleet's certificate authority is replaced as well (plan F-026).

--without lists members left out without revoking them (a node that is switched off). They miss the change and need
the new secret by hand (` + "`fleet secret export`" + `) when they come back.

The change waits for every other member. Nodes that run without replication take no part: give them the new secret
by hand once the change is done.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v rotationView
			if err := a.do(cmd.Context(), http.MethodPost, rotationPath, map[string][]string{"revoke": splitIDs(revoke), "without": splitIDs(without)}, &v); err != nil {
				return err
			}
			printRotation(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	c.Flags().StringVar(&revoke, "revoke", "", "comma-separated members to cut off first")
	c.Flags().StringVar(&without, "without", "", "comma-separated members to leave out without revoking")
	return c
}

// newSecretRotationCommand groups the commands for a change that is running.
func newSecretRotationCommand() *cobra.Command {
	root := &cobra.Command{Use: "rotation", Short: "Look at, stop or finish a running change of the fleet secret"}
	var sf, af, wf secretFlags
	status := &cobra.Command{
		Use: "status", Short: "Show how far the change has got and which members it waits for", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := sf.session(cmd)
			if err != nil {
				return err
			}
			var v rotationView
			if err := a.do(cmd.Context(), http.MethodGet, rotationPath, nil, &v); err != nil {
				return err
			}
			printRotation(cmd.OutOrStdout(), v)
			return nil
		},
	}
	abort := &cobra.Command{
		Use: "abort", Short: "Stop a change that has not reached the switch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := af.session(cmd)
			if err != nil {
				return err
			}
			if err := a.do(cmd.Context(), http.MethodDelete, rotationPath, nil, nil); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "The change was stopped. Nothing was switched.")
			return nil
		},
	}
	without := &cobra.Command{
		Use: "without <id>...", Short: "Leave members out of a running change so it can finish", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := wf.session(cmd)
			if err != nil {
				return err
			}
			var v rotationView
			if err := a.do(cmd.Context(), http.MethodPost, rotationPath+"/without", map[string][]string{"ids": args}, &v); err != nil {
				return err
			}
			printRotation(cmd.OutOrStdout(), v)
			return nil
		},
	}
	sf.add(status)
	af.add(abort)
	wf.add(without)
	root.AddCommand(status, abort, without)
	return root
}
