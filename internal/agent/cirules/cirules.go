// Package cirules holds the network rules that keep a build job off everything private on its node. There is one
// copy of the rules (pi_ci.nft). The agent renders it for a runner node and the CI check renders the same file.
package cirules

import (
	_ "embed"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

//go:embed pi_ci.nft
var template string

// Table is the nftables table the rules live in.
const Table = "pi_ci"

// Params are what differs between nodes.
type Params struct {
	JobUID  int    // the job user's id; 0 is refused: that would match root
	GitAddr string // the one private IPv4 address jobs may reach
	GitPort int
}

// Render fills the placeholders. It refuses values that could change what the rules say.
func Render(p Params) (string, error) {
	if p.JobUID < 1 {
		return "", fmt.Errorf("the job user's id must be above 0, not %d", p.JobUID)
	}
	a, err := netip.ParseAddr(p.GitAddr)
	if err != nil || !a.Is4() {
		return "", fmt.Errorf("the git server address %q must be an IPv4 address", p.GitAddr)
	}
	if p.GitPort < 1 || p.GitPort > 65535 {
		return "", fmt.Errorf("the git server port %d is not a port", p.GitPort)
	}
	r := strings.NewReplacer("@JOB_UID@", strconv.Itoa(p.JobUID), "@GIT_ADDR@", a.String(), "@GIT_PORT@", strconv.Itoa(p.GitPort))
	return r.Replace(template), nil
}

// Template is the file as written, with its placeholders. The CI check reads this same file.
func Template() string { return template }
