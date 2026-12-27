package controller

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const signingKeyPath = "/api/v1/fleet/keys/signing"

// keyChangeView is what the controller answers about a change of the sign-in key. It never holds a key.
type keyChangeView struct {
	Running      bool     `json:"running"`
	Phase        string   `json:"phase"`
	Members      []string `json:"members"`
	Late         []string `json:"late"`
	Now          bool     `json:"now"`
	OldKeyUntil  string   `json:"old_key_until"`
	AgeSeconds   int64    `json:"age_seconds"`
	Overdue      bool     `json:"overdue"`
	OverdueAfter string   `json:"overdue_after"`
}

func printKeyChange(w io.Writer, v keyChangeView) {
	if !v.Running {
		fmt.Fprintln(w, "No change of the sign-in key is running.")
		return
	}
	fmt.Fprintf(w, "A change of the sign-in key is running: step %q, %s old, for %s.\n",
		v.Phase, (time.Duration(v.AgeSeconds) * time.Second).Round(time.Second), strings.Join(v.Members, ", "))
	fmt.Fprintf(w, "The old key stops working at %s.\n", v.OldKeyUntil)
	if len(v.Late) > 0 {
		fmt.Fprintf(w, "Waiting for: %s\n", strings.Join(v.Late, ", "))
	}
	if v.Overdue {
		fmt.Fprintf(w, "It has run for more than %s. Wait for the members above, or leave them out with `fleet keys without <id>`.\n", v.OverdueAfter)
	}
}

// NewKeysCommand builds `fleet keys`: changing the keys every member holds, on a running fleet.
func NewKeysCommand() *cobra.Command {
	root := &cobra.Command{Use: "keys", Short: "Change the sign-in key on a running fleet"}
	root.AddCommand(newKeysRotateCommand(), newKeysStatusCommand(), newKeysAbortCommand(), newKeysWithoutCommand())
	return root
}

func newKeysRotateCommand() *cobra.Command {
	var f secretFlags
	var signing, now bool
	c := &cobra.Command{
		Use:   "rotate --signing [--now]",
		Short: "Change the key that sign-ins are made with (admin sign-in; run it against the node that leads)",
		Long: `Makes a new sign-in key, shares it with every member sealed under the fleet secret, and switches the members to
it in steps. When it finishes the old key is dropped everywhere, so everyone has to sign in again. Until then the old key is
still accepted: that only avoids errors while members switch at different moments, it does not keep anyone signed in.

--now drops the old key at the switch instead of when the change finishes. Use it after a node was
lost or taken over, because a copy of the old key would sign in as anyone. It is refused while a node removed as
compromised is still waiting for the fleet secret to be changed (` + "`fleet secret rotate`" + `).

The change waits for every member. Nodes that run without replication take no part.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !signing {
				return errors.New("say which key to change: --signing (the key sign-ins are made with)")
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v keyChangeView
			if err := a.do(cmd.Context(), http.MethodPost, signingKeyPath, map[string]bool{"now": now}, &v); err != nil {
				return err
			}
			printKeyChange(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	c.Flags().BoolVar(&signing, "signing", false, "change the key that sign-ins are made with")
	c.Flags().BoolVar(&now, "now", false, "sign everyone out at the switch (after a compromise)")
	return c
}

func newKeysStatusCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use: "status", Short: "Show how far the change has got, when the old key stops working and which members it waits for", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v keyChangeView
			if err := a.do(cmd.Context(), http.MethodGet, signingKeyPath, nil, &v); err != nil {
				return err
			}
			printKeyChange(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	return c
}

func newKeysAbortCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use: "abort", Short: "Stop a change that has not reached the switch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			if err := a.do(cmd.Context(), http.MethodDelete, signingKeyPath, nil, nil); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "The change was stopped. Nothing was switched.")
			return nil
		},
	}
	f.add(c)
	return c
}

func newKeysWithoutCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use: "without <id>...", Short: "Leave members out of a running change so it can finish", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v keyChangeView
			if err := a.do(cmd.Context(), http.MethodPost, signingKeyPath+"/without", map[string][]string{"ids": args}, &v); err != nil {
				return err
			}
			printKeyChange(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	return c
}
