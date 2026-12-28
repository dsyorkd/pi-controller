package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const pinsPath = "/api/v1/fleet/pins"

// pinStatusView is what the controller answers about pinned member keys.
type pinStatusView struct {
	Pinned []struct {
		ID          string    `json:"id"`
		Fingerprint string    `json:"fingerprint"`
		By          string    `json:"by"`
		Since       time.Time `json:"since"`
	} `json:"pinned"`
	Missing  []string `json:"missing"`
	Required bool     `json:"required"`
}

func printPins(w io.Writer, v pinStatusView) {
	if len(v.Pinned) == 0 {
		fmt.Fprintln(w, "Members with a pinned key: none")
	} else {
		fmt.Fprintln(w, "Members with a pinned key (key fingerprint, how it was made):")
		for _, p := range v.Pinned {
			fmt.Fprintf(w, "  %-16s %s  %s, %s\n", p.ID, p.Fingerprint, p.By, p.Since.Format("2006-01-02 15:04 MST"))
		}
	}
	fmt.Fprintf(w, "Members without one: %s\n", listOrNone(v.Missing))
	if v.Required {
		fmt.Fprintln(w, "Pinned keys are required: a member without one is refused.")
		return
	}
	fmt.Fprintln(w, "Pinned keys are not required yet: a member without one is still accepted.")
	if len(v.Missing) == 0 {
		fmt.Fprintln(w, "Every member has one. Check each fingerprint against the member's own key first (see `pi fleet pins status --help`), then run `pi fleet pins require`.")
	}
}

func listOrNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// NewPinsCommand builds `fleet pins`: the public key admitted for each member.
func NewPinsCommand() *cobra.Command {
	root := &cobra.Command{Use: "pins", Short: "Show and require the public keys admitted for the fleet's members"}
	root.AddCommand(newPinsStatusCommand(), newPinsRequireCommand())
	return root
}

func newPinsStatusCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use: "status", Short: "Show which members have a pinned key and whether pins are required", Args: cobra.NoArgs,
		Long: `Shows, for each member, a short fingerprint of its pinned key and how the pin was made: "enrol" (made when the node was
admitted), "renewal" (moved when its certificate was renewed) or "self" (the member pinned itself the first time it saw no pin).

A member without a pin yet could be given a false one by someone who holds a stolen root key and connects as it first, so
before turning on ` + "`pi fleet pins require`" + ` compare each fingerprint with the member's own key. On the member:

  openssl x509 -in <data dir>/raft-tls/node.pem -noout -pubkey | openssl pkey -pubin -outform DER | sha256sum

The first 8 bytes of that hash, written in pairs with colons, are the fingerprint shown here.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v pinStatusView
			if err := a.do(cmd.Context(), http.MethodGet, pinsPath, nil, &v); err != nil {
				return err
			}
			printPins(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	return c
}

func newPinsRequireCommand() *cobra.Command {
	var f secretFlags
	c := &cobra.Command{
		Use:   "require",
		Short: "Refuse a member that has no pinned key (admin sign-in; run it against the node that leads)",
		Long: `Turns on the rule that every member's certificate must carry the public key that was admitted for it. It is refused,
naming them, while any member has none. A member pins its own key shortly after it starts on a build that knows pins, so
update every member first. Members enrolled later are pinned when they are enrolled.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v pinStatusView
			if err := a.do(cmd.Context(), http.MethodPost, pinsPath+"/require", nil, &v); err != nil {
				return err
			}
			printPins(cmd.OutOrStdout(), v)
			return nil
		},
	}
	f.add(c)
	return c
}
