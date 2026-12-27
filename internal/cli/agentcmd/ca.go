package agentcmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/catrust"
)

// NewCACommand builds `ca`, which puts the fleet CA in this machine's trust store.
func NewCACommand() *cobra.Command {
	var controller, fingerprint, which, remove string
	root := &cobra.Command{Use: "ca", Short: "Trust the fleet certificate authority on this node"}

	trust := &cobra.Command{
		Use:   "trust",
		Short: "Add the fleet CA to this node's trust store (run as root)",
		Long: `Downloads the CA certificate from a controller and adds it to the system trust
store, so tools on this node accept certificates your fleet signed.

The controller's own certificate may be self-signed, so the download is not
trusted by itself. You must pass the CA fingerprint shown on the Certificates
page, and the certificate is only installed if it matches.

While the root is being replaced, run it once for each root (--which next for
the new one, before it signs). A node keeps trusting every root added this way
until you take one out with --remove <fingerprint>, so remove the old root only
when nothing still uses it.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("changing the trust store needs root: run with sudo")
			}
			if remove != "" {
				if controller != "" || fingerprint != "" || which != "" {
					return fmt.Errorf("--remove stands alone: give it the fingerprint of the certificate to take out, and nothing else")
				}
				store, err := catrust.Detect()
				if err != nil {
					return err
				}
				if err := store.RemoveFingerprint(remove, nil); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Removed the certificate %s from this node's trust store.\n", catrust.NormalizeFingerprint(remove))
				return nil
			}
			if controller == "" {
				return fmt.Errorf("--controller is required, for example https://pi-03:8080")
			}
			store, err := catrust.Detect()
			if err != nil {
				return err
			}
			pem, err := catrust.FetchWhich(controller, fingerprint, which)
			if err != nil {
				return err
			}
			if err := store.Add(pem, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Trusted the fleet CA (%s) on this node.\n", catrust.NormalizeFingerprint(fingerprint))
			return nil
		},
	}
	trust.Flags().StringVar(&controller, "controller", "", "controller URL, e.g. https://pi-03:8080")
	trust.Flags().StringVar(&fingerprint, "fingerprint", "", "SHA-256 fingerprint of the CA, from the Certificates page")
	trust.Flags().StringVar(&which, "which", "", "current (default), next (the new root of a replacement, before it signs) or old")
	trust.Flags().StringVar(&remove, "remove", "", "take the certificate with this SHA-256 fingerprint out of the trust store (the old root, once nothing uses it)")

	untrust := &cobra.Command{
		Use:   "untrust",
		Short: "Remove every fleet CA added by pi ca trust from this node (run as root)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("changing the trust store needs root: run with sudo")
			}
			store, err := catrust.Detect()
			if err != nil {
				return err
			}
			if err := store.Remove(nil); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Removed the fleet CA from this node.")
			return nil
		},
	}

	root.AddCommand(trust, untrust)
	return root
}
