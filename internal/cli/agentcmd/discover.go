package agentcmd

import (
	"context"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

const discoverWait = 3 * time.Second

// discoverController browses the network and returns the one control plane
// that answered, or an error saying why it cannot choose.
func discoverController(ctx context.Context) (discovery.Controller, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fmt.Println("Looking for a control plane on this network...")
	found, err := discovery.Find(ctx, discoverWait)
	more, _ := findViaDNS(ctx, "", "")
	found = mergeControllers(found, more)
	if err != nil && len(found) == 0 {
		return discovery.Controller{}, err
	}
	return discovery.Pick(found)
}

// NewDiscoverCommand builds the `discover` command.
func NewDiscoverCommand() *cobra.Command {
	var domain, dnsServer string
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "List control planes announcing themselves on this network",
		Long: `Browse the local network (mDNS) for control planes and print what answers.
This only shows where a control plane might be. Verify it with --pin or
--ca-file when you join.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Println("Looking for control planes on this network...")
			found, err := discovery.Find(cmd.Context(), discoverWait)
			if err != nil && domain == "" && discovery.SearchDomain() == "" {
				return err
			}
			more, derr := findViaDNS(cmd.Context(), domain, dnsServer)
			found = mergeControllers(found, more)
			if len(found) == 0 && derr != nil {
				fmt.Println("DNS-SD:", derr)
			}
			if len(found) == 0 {
				fmt.Println("None found. Check that a control plane is running on this network, with discovery enabled.")
				return nil
			}
			for _, c := range found {
				v := ""
				if c.Version != "" {
					v = "  version " + c.Version
				}
				fmt.Printf("%s  %s%s\n", c.URL(), c.Name, v)
			}
			fmt.Println("\nJoin with: pi join --token <token> --pin <sha256//...>   (add --controller <url> to choose one)")
			return nil
		},
	}
	cmd.Flags().StringVar(&domain, "domain", "", "DNS-SD domain to browse as well as mDNS (default: this machine's DNS search domain)")
	cmd.Flags().StringVar(&dnsServer, "dns-server", "", "DNS server to ask, host[:port] (default: the system resolver)")
	return cmd
}

// findViaDNS browses unicast DNS-SD. With no domain it uses the search domain
// the machine got from DHCP; with neither it quietly finds nothing.
func findViaDNS(ctx context.Context, domain, server string) ([]discovery.Controller, error) {
	if domain == "" {
		domain = discovery.SearchDomain()
	}
	if domain == "" {
		return nil, nil
	}
	if server != "" {
		if _, _, err := net.SplitHostPort(server); err != nil {
			server = net.JoinHostPort(server, "53")
		}
	}
	return discovery.FindDNS(ctx, domain, server)
}

// mergeControllers joins two result lists, once per URL, in a stable order.
func mergeControllers(a, b []discovery.Controller) []discovery.Controller {
	seen := map[string]bool{}
	var out []discovery.Controller
	for _, c := range append(a, b...) {
		if !seen[c.URL()] {
			seen[c.URL()] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].URL() < out[j].URL() })
	return out
}
