package agentcmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/catrust"
)

// NewCACommand builds `ca`, which puts the fleet CA in this machine's trust store.
func NewCACommand() *cobra.Command {
	var controller, fingerprint string
	root := &cobra.Command{Use: "ca", Short: "Trust the fleet certificate authority on this node"}

	trust := &cobra.Command{
		Use:   "trust",
		Short: "Add the fleet CA to this node's trust store (run as root)",
		Long: `Downloads the CA certificate from a controller and adds it to the system trust
store, so tools on this node accept certificates your fleet signed.

The controller's own certificate may be self-signed, so the download is not
trusted by itself. You must pass the CA fingerprint shown on the Certificates
page, and the certificate is only installed if it matches.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("changing the trust store needs root: run with sudo")
			}
			if controller == "" {
				return fmt.Errorf("--controller is required, for example https://pi-03:8080")
			}
			store, err := catrust.Detect()
			if err != nil {
				return err
			}
			pem, err := catrust.Fetch(controller, fingerprint)
			if err != nil {
				return err
			}
			if err := store.Install(pem, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Trusted the fleet CA (%s) on this node.\n", catrust.NormalizeFingerprint(fingerprint))
			return nil
		},
	}
	trust.Flags().StringVar(&controller, "controller", "", "controller URL, e.g. https://pi-03:8080")
	trust.Flags().StringVar(&fingerprint, "fingerprint", "", "SHA-256 fingerprint of the CA, from the Certificates page")

	untrust := &cobra.Command{
		Use:   "untrust",
		Short: "Remove the fleet CA from this node's trust store (run as root)",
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
