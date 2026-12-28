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

const (
	signingKeyPath = "/api/v1/fleet/keys/signing"
	storedKeyPath  = "/api/v1/fleet/keys/stored"
)

// keyFlags say which shared key a command is about.
type keyFlags struct{ signing, stored bool }

func (k *keyFlags) add(c *cobra.Command) {
	c.Flags().BoolVar(&k.signing, "signing", false, "the key that sign-ins are made with")
	c.Flags().BoolVar(&k.stored, "stored", false, "the key that seals stored secrets (agent tokens, kubeconfigs)")
}

// path is the route of the one key named; with neither (or both) named it says so.
func (k keyFlags) path() (string, error) {
	switch {
	case k.signing && !k.stored:
		return signingKeyPath, nil
	case k.stored && !k.signing:
		return storedKeyPath, nil
	default:
		return "", errors.New("say which key: --signing (the key sign-ins are made with) or --stored (the key that seals stored secrets)")
	}
}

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

func printKeyChange(w io.Writer, name string, v keyChangeView) {
	if !v.Running {
		fmt.Fprintf(w, "No change of the %s key is running.\n", name)
		return
	}
	fmt.Fprintf(w, "A change of the %s key is running: step %q, %s old, for %s.\n", name,
		v.Phase, (time.Duration(v.AgeSeconds) * time.Second).Round(time.Second), strings.Join(v.Members, ", "))
	fmt.Fprintf(w, "The old key stops working at %s.\n", v.OldKeyUntil)
	if len(v.Late) > 0 {
		fmt.Fprintf(w, "Waiting for: %s\n", strings.Join(v.Late, ", "))
	}
	if v.Overdue {
		fmt.Fprintf(w, "It has run for more than %s. Wait for the members above, or leave them out with `fleet keys without --signing|--stored <id>`.\n", v.OverdueAfter)
	}
}

// keyName is how a route's key is called in what the commands print.
func keyName(path string) string {
	if path == storedKeyPath {
		return "stored-secrets"
	}
	return "sign-in"
}

// NewKeysCommand builds `fleet keys`: changing the keys every member holds, on a running fleet.
func NewKeysCommand() *cobra.Command {
	root := &cobra.Command{Use: "keys", Short: "Change the sign-in key or the stored-secrets key on a running fleet"}
	root.AddCommand(newKeysRotateCommand(), newKeysStatusCommand(), newKeysAbortCommand(), newKeysWithoutCommand())
	return root
}

func newKeysRotateCommand() *cobra.Command {
	var f secretFlags
	var k keyFlags
	var now bool
	c := &cobra.Command{
		Use:   "rotate (--signing [--now] | --stored)",
		Short: "Change a shared key (admin sign-in; run it against the node that leads)",
		Long: `Makes a new key, shares it with every member sealed under the fleet secret, and switches the members to it in steps.

--signing changes the key that sign-ins are made with. When the change finishes the old key is dropped everywhere, so
everyone has to sign in again. Until then the old key is still accepted: that only avoids errors while members switch at
different moments, it does not keep anyone signed in. --now drops the old key at the switch instead of when the change
finishes. Use it after a node was lost or taken over, because a copy of the old key would sign in as anyone.

--stored changes the key that seals stored secrets (agent tokens, K3s tokens, kubeconfigs). Every member seals what it
holds again under the new key before the old one is dropped; nobody has to sign in again. It starts only when every
member is online and has told the fleet that it reads the new sealed format (an older build, or a member that is
switched off, holds it back and is named).

Both are refused while a node removed as compromised is still waiting for the fleet secret to be changed
(` + "`fleet secret rotate`" + `), and while another change of a key or of the fleet secret runs. The change waits for every
member. Nodes that run without replication take no part.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := k.path()
			if err != nil {
				return err
			}
			if now && path == storedKeyPath {
				return errors.New("--now is for the sign-in key (--signing); the stored-secrets key has no old key to cut off at once")
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v keyChangeView
			if err := a.do(cmd.Context(), http.MethodPost, path, map[string]bool{"now": now}, &v); err != nil {
				return err
			}
			printKeyChange(cmd.OutOrStdout(), keyName(path), v)
			return nil
		},
	}
	f.add(c)
	k.add(c)
	c.Flags().BoolVar(&now, "now", false, "drop the old sign-in key at the switch (after a compromise)")
	return c
}

func newKeysStatusCommand() *cobra.Command {
	var f secretFlags
	var k keyFlags
	c := &cobra.Command{
		Use: "status [--signing | --stored]", Short: "Show how far a change has got and which members it waits for (both keys when none is named)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths := []string{signingKeyPath, storedKeyPath}
			if p, err := k.path(); err == nil {
				paths = []string{p}
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			for _, path := range paths {
				var v keyChangeView
				if err := a.do(cmd.Context(), http.MethodGet, path, nil, &v); err != nil {
					return err
				}
				printKeyChange(cmd.OutOrStdout(), keyName(path), v)
			}
			return nil
		},
	}
	f.add(c)
	k.add(c)
	return c
}

func newKeysAbortCommand() *cobra.Command {
	var f secretFlags
	var k keyFlags
	c := &cobra.Command{
		Use: "abort (--signing | --stored)", Short: "Stop a change that has not reached the switch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := k.path()
			if err != nil {
				return err
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			if err := a.do(cmd.Context(), http.MethodDelete, path, nil, nil); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "The change was stopped. Nothing was switched.")
			return nil
		},
	}
	f.add(c)
	k.add(c)
	return c
}

func newKeysWithoutCommand() *cobra.Command {
	var f secretFlags
	var k keyFlags
	c := &cobra.Command{
		Use: "without (--signing | --stored) <id>...", Short: "Leave members out of a running change so it can finish", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := k.path()
			if err != nil {
				return err
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v keyChangeView
			if err := a.do(cmd.Context(), http.MethodPost, path+"/without", map[string][]string{"ids": args}, &v); err != nil {
				return err
			}
			printKeyChange(cmd.OutOrStdout(), keyName(path), v)
			return nil
		},
	}
	f.add(c)
	k.add(c)
	return c
}
