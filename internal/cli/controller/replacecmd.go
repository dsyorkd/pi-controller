package controller

import (
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
)

const replacementPath = "/api/v1/ca/replacement"

// replaceView is what the controller answers about a replacement of the CA root. It holds fingerprints, never a key.
type replaceView struct {
	Mode           string `json:"mode"`
	Phase          string `json:"phase"`
	StartedAt      string `json:"started_at"`
	OldFingerprint string `json:"old_fingerprint"`
	NewFingerprint string `json:"new_fingerprint"`
	TokensRemoved  int    `json:"tokens_removed"`
}

// printReplacement says where the replacement stands and what to do next.
func printReplacement(w io.Writer, v replaceView) {
	kind := "planned"
	if v.Mode == "stolen" {
		kind = "after a theft"
	}
	fmt.Fprintf(w, "Replacement of the CA root (%s), started %s.\n  old root: %s\n  new root: %s\n", kind, v.StartedAt, v.OldFingerprint, v.NewFingerprint)
	if v.TokensRemoved > 0 {
		fmt.Fprintf(w, "  %d unused join tokens were invalidated.\n", v.TokensRemoved)
	}
	switch v.Phase {
	case "prepared":
		fmt.Fprintln(w, "Step 1 of 3 done: the new root exists and signs nothing yet. Put it on your devices and nodes next\n(download it with `which=next` on /api/v1/ca/certificate), then run `pi ca replace switch`.")
	case "switched":
		fmt.Fprintln(w, "Step 2 of 3 done: new certificates now come from the new root. Issue the certificates you use again, check every\ndevice trusts the new root, then run `pi ca replace retire --old-fingerprint <old root>`.")
	case "retiring":
		fmt.Fprintln(w, "The old root is being retired; the controller finishes it at its next start.")
	}
}

// NewReplaceCommand builds `ca replace`: replacing the root certificate authority on a controller that runs on its own.
func NewReplaceCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "replace",
		Short: "Replace the root CA: start, switch, retire (admin sign-in; a controller that runs without a fleet)",
		Long: `Replaces the root certificate authority in three steps, so devices and services are never left without a root they trust:

  start    makes a new root beside the current one. Nothing is signed with it yet.
  switch   makes the new root the one that signs. Do it after your devices trust the new root.
  retire   destroys the old root's key. It cannot be undone and needs the old root's fingerprint.

Use start --stolen when the root's key was stolen or may have been. That replacement never widens what the root may sign
for, invalidates join tokens nobody has used yet, and never lets the old key sign again. A fleet that shares its root is
refused: replacing a shared root is not built yet.`,
	}
	root.AddCommand(
		replaceStep("start", "Make a new root beside the current one", http.MethodPost, ""),
		replaceStep("switch", "Make the new root the one that signs", http.MethodPost, "/switch"),
		replaceStep("switch-back", "Return signing to the old root (planned replacement only, before retire)", http.MethodPost, "/switch-back"),
		replaceStep("status", "Show how far the replacement has got", http.MethodGet, ""),
		replaceStep("abort", "Drop the new root before anything was signed with it", http.MethodDelete, ""),
		replaceStep("retire", "Destroy the old root's key and keep only the new root", http.MethodPost, "/retire"),
	)
	return root
}

// replaceStep builds one of the subcommands; they differ only in the route and the flags they take.
func replaceStep(name, short, method, suffix string) *cobra.Command {
	var f secretFlags
	var stolen bool
	var oldFingerprint string
	c := &cobra.Command{
		Use: name, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var in any
			switch name {
			case "start":
				in = map[string]bool{"stolen": stolen}
			case "retire":
				if oldFingerprint == "" {
					return fmt.Errorf("retiring cannot be undone: pass --old-fingerprint with the old root's fingerprint (`pi ca replace status` shows it)")
				}
				in = map[string]string{"old_fingerprint": oldFingerprint}
			}
			a, err := f.session(cmd)
			if err != nil {
				return err
			}
			var v replaceView
			out := any(&v)
			if method == http.MethodDelete {
				out = nil
			}
			if err := a.do(cmd.Context(), method, replacementPath+suffix, in, out); err != nil {
				return err
			}
			switch {
			case name == "abort":
				fmt.Fprintln(cmd.OutOrStdout(), "The new root was dropped. Nothing was switched.")
			case name == "retire":
				fmt.Fprintf(cmd.OutOrStdout(), "The old root (%s) was retired. Only the new root (%s) is left.\n", v.OldFingerprint, v.NewFingerprint)
			default:
				printReplacement(cmd.OutOrStdout(), v)
			}
			return nil
		},
	}
	f.add(c)
	switch name {
	case "start":
		c.Flags().BoolVar(&stolen, "stolen", false, "the root's key was stolen or may have been")
	case "retire":
		c.Flags().StringVar(&oldFingerprint, "old-fingerprint", "", "SHA-256 fingerprint of the old root, to confirm it is the one to retire")
	}
	return c
}
