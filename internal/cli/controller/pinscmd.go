package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

const pinsPath = "/api/v1/fleet/pins"

// pinStatusView is what the controller answers about pinned member keys.
type pinStatusView struct {
	Pinned   []string `json:"pinned"`
	Missing  []string `json:"missing"`
	Required bool     `json:"required"`
}

func printPins(w io.Writer, v pinStatusView) {
	fmt.Fprintf(w, "Members with a pinned key: %s\n", listOrNone(v.Pinned))
	fmt.Fprintf(w, "Members without one: %s\n", listOrNone(v.Missing))
	if v.Required {
		fmt.Fprintln(w, "Pinned keys are required: a member without one is refused.")
		return
	}
	fmt.Fprintln(w, "Pinned keys are not required yet: a member without one is still accepted.")
	if len(v.Missing) == 0 {
		fmt.Fprintln(w, "Every member has one: run `pi fleet pins require` to turn the rule on.")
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
