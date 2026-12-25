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

// IDRange is a block of sub-ids from /etc/subuid: Count ids starting at Start.
type IDRange struct{ Start, Count int }

// Params are what differs between nodes.
type Params struct {
	JobUID  int       // the job user's id; 0 is refused: that would match root
	SubIDs  []IDRange // the job user's sub-id ranges: the host ids of every process running under another user inside its containers
	GitAddr string    // the one private IPv4 address jobs may reach
	GitPort int
	DNS     []string // the node's name servers (IPv4), reachable on port 53 only; the stub resolver 127.0.0.53 is always included
}

// MaxNameServers is how many name servers besides the stub resolver jobs may ask.
const MaxNameServers = 3

// UnusableNameServer says why an address must never be opened to jobs as a name server, or "" when it may be: an
// address that is this machine's own or that reaches no other machine would open a service of the node itself, and
// multicast, link-local and the unspecified address are not name servers at all. (Whether an address is the node's own
// is the agent's to check: it needs the node's addresses.)
func UnusableNameServer(a netip.Addr) string {
	switch {
	case a.IsUnspecified():
		return "the unspecified address"
	case a.IsLoopback():
		return "a loopback address"
	case a.IsMulticast():
		return "a multicast address"
	case a.IsLinkLocalUnicast():
		return "a link-local address"
	}
	return ""
}

// StubResolver is the local resolver systemd-resolved listens on; jobs may always ask it.
const StubResolver = "127.0.0.53"

// maxID is the largest id the kernel hands out to a user (a 32-bit id, with -1 kept back).
const maxID int64 = 4294967294

// Render fills the placeholders. It refuses values that could change what the rules say.
func Render(p Params) (string, error) {
	ids, err := idSet(p)
	if err != nil {
		return "", err
	}
	a, err := netip.ParseAddr(p.GitAddr)
	if err != nil || !a.Is4() {
		return "", fmt.Errorf("the git server address %q must be an IPv4 address", p.GitAddr)
	}
	if p.GitPort < 1 || p.GitPort > 65535 {
		return "", fmt.Errorf("the git server port %d is not a port", p.GitPort)
	}
	dns, err := nameServerSet(p.DNS)
	if err != nil {
		return "", err
	}
	r := strings.NewReplacer("@DNS_ADDRS@", "{ "+strings.Join(dns, ", ")+" }", "@JOB_UIDS@", "{ "+strings.Join(ids, ", ")+" }", "@GIT_ADDR@", a.String(), "@GIT_PORT@", strconv.Itoa(p.GitPort))
	return r.Replace(template), nil
}

// idSet lists the job user's own id and its sub-id ranges, as nftables writes them.
func idSet(p Params) ([]string, error) {
	if p.JobUID < 1 {
		return nil, fmt.Errorf("the job user's id must be above 0, not %d", p.JobUID)
	}
	if len(p.SubIDs) == 0 {
		return nil, fmt.Errorf("the job user has no sub-id range: processes under another user inside a container would not be judged")
	}
	ids := []string{strconv.Itoa(p.JobUID)}
	for _, r := range p.SubIDs {
		if r.Start < 1 || r.Count < 1 || int64(r.Start)+int64(r.Count)-1 > maxID {
			return nil, fmt.Errorf("the sub-id range %d+%d is not a usable range", r.Start, r.Count)
		}
		ids = append(ids, fmt.Sprintf("%d-%d", r.Start, int64(r.Start)+int64(r.Count)-1))
	}
	return ids, nil
}

// nameServerSet is the stub resolver followed by the given servers, each once. It refuses a server that is not an IPv4
// address, one that must never be opened to jobs, and more than MaxNameServers of them.
func nameServerSet(servers []string) ([]string, error) {
	dns := []string{StubResolver}
	for _, d := range servers {
		da, err := netip.ParseAddr(d)
		if err != nil || !da.Is4() {
			return nil, fmt.Errorf("the name server %q must be an IPv4 address", d)
		}
		if da.String() == StubResolver || contains(dns, da.String()) {
			continue
		}
		if why := UnusableNameServer(da); why != "" {
			return nil, fmt.Errorf("the name server %s cannot be allowed to jobs: it is %s", da, why)
		}
		dns = append(dns, da.String())
	}
	if len(dns) > MaxNameServers+1 {
		return nil, fmt.Errorf("at most %d name servers can be allowed to jobs, not %d", MaxNameServers, len(dns)-1)
	}
	return dns, nil
}

// Template is the file as written, with its placeholders. The CI check reads this same file.
func Template() string { return template }

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}
