package agentcmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/bootcfg"
)

// NewBootConfigCommand builds the `boot-config` command.
func NewBootConfigCommand() *cobra.Command {
	var c bootcfg.Config
	var boot string
	cmd := &cobra.Command{
		Use:   "boot-config",
		Short: "Prepare a Raspberry Pi OS SD card so the Pi joins on its first boot",
		Long: `Run this on your own computer with the SD card's boot partition mounted
(bootfs). It writes pi-join.conf and pi-join.sh there and adds a runcmd entry to
cloud-init's user-data, so the Pi installs the pi client and joins this control
plane the first time it boots with a network. The join token is deleted from the
card after use.

Needs Raspberry Pi OS Trixie or later (cloud-init). Flash and customize the card
first (Wi-Fi, SSH), then run this.`,
		Example: `  pi boot-config --boot /Volumes/bootfs --controller https://pi-controller.lan:8080 --token pij_...`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if c.Token == "" {
				c.Token = os.Getenv("PI_JOIN_TOKEN")
			}
			if err := bootcfg.Apply(boot, c); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Done. Eject the card and boot the Pi; it joins %s on first boot.\n", c.Server)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&boot, "boot", "", "mounted boot partition of the SD card")
	f.StringVar(&c.Server, "controller", "", "control plane REST base URL the Pi can reach")
	f.StringVar(&c.Token, "token", "", "join token (or set PI_JOIN_TOKEN)")
	f.StringVar(&c.Pin, "pin", "", "control plane public key pin (sha256//...) for a self-signed certificate")
	f.StringVar(&c.Name, "name", "", "node name (default: the Pi's hostname)")
	f.BoolVar(&c.Insecure, "insecure", false, "allow an http:// controller URL")
	_ = cmd.MarkFlagRequired("boot")
	_ = cmd.MarkFlagRequired("controller")
	return cmd
}
