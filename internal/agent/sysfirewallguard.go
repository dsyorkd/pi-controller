package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"google.golang.org/grpc/peer"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The lockout guard. A firewall change can cut a node off from its controller,
// from the person using SSH, from its cluster or from its boot disk, and a
// rollback that needs the network would not help. So before anything is
// changed the agent works out what must stay reachable, checks the rules the
// node would have afterwards (not only the rule being added), and refuses what
// cannot be shown safe. Whatever cannot be read is "cannot tell" and refuses.

// agentConfiguredPort is the port the agent was started on; the port a call
// arrives on is used as well, so a different one is never missed.
var agentConfiguredPort atomic.Int32

// SetAgentPort tells the guard which port the agent serves on.
func SetAgentPort(p int) { agentConfiguredPort.Store(int32(p)) } //nolint:gosec // a port is 16 bits

type portRange struct{ lo, hi int }

func (a portRange) overlaps(b portRange) bool { return a.lo <= b.hi && b.lo <= a.hi }
func (a portRange) contains(b portRange) bool { return a.lo <= b.lo && b.hi <= a.hi }
func (a portRange) String() string {
	if a.lo == a.hi {
		return strconv.Itoa(a.lo)
	}
	return fmt.Sprintf("%d:%d", a.lo, a.hi)
}

// parsePortRange reads "8080", "8000:8100" or "8000-8100".
func parsePortRange(s string) (portRange, error) {
	s = strings.TrimSpace(s)
	lo, hi, ranged := strings.Cut(strings.ReplaceAll(s, "-", ":"), ":")
	a, err := strconv.ParseUint(lo, 10, 16)
	if err != nil || a == 0 {
		return portRange{}, fmt.Errorf("%q is not a port between 1 and 65535", s)
	}
	b := a
	if ranged {
		if b, err = strconv.ParseUint(hi, 10, 16); err != nil || b < a || b == 0 {
			return portRange{}, fmt.Errorf("%q is not a port range such as 8000:8100", s)
		}
	}
	return portRange{int(a), int(b)}, nil
}

// portList reads a list such as "80,443" or "8000:8100"; ok is false when any
// part is not a number (a service name that could not be resolved).
func portList(s string) (rs []portRange, ok bool) {
	for _, p := range strings.Split(s, ",") {
		r, err := parsePortRange(p)
		if err != nil {
			return nil, false
		}
		rs = append(rs, r)
	}
	return rs, len(rs) > 0
}

// keepEntry is a port that must stay reachable, and why.
type keepEntry struct {
	proto string
	ports portRange
	why   string
}

func (k keepEntry) String() string { return fmt.Sprintf("%s/%s (%s)", k.ports, k.proto, k.why) }

// keepSet is everything a firewall change must leave reachable.
type keepSet struct {
	entries []keepEntry
	ifaces  []string // interfaces whose incoming traffic must be let in (the cluster network)
	netboot bool
	why     string // set when the list could not be built: nothing can be changed then
}

// keepProcesses are the programs whose listening ports a change must not close.
var keepProcesses = map[string]string{
	"sshd": "SSH", "pi-agent": "this agent", "pi-controller": "the controller and the fleet",
	"k3s": "K3s", "k3s-server": "K3s", "k3s-agent": "K3s", "etcd": "K3s", "kubelet": "K3s",
	"dnsmasq": "DNS", "unbound": "DNS", "named": "DNS", "pihole-FTL": "DNS", "coredns": "DNS",
}

func isLoopback(addr string) bool {
	a := strings.SplitN(addr, "%", 2)[0]
	if ip, err := netip.ParseAddr(a); err == nil {
		return ip.IsLoopback()
	}
	return false
}

// localPort is the port a call reached the agent on.
func localPort(ctx context.Context) int {
	if p, ok := peer.FromContext(ctx); ok && p.LocalAddr != nil {
		if _, port := splitHostPort(p.LocalAddr.String()); port > 0 {
			return port
		}
	}
	return 0
}

// peerAddress is the other end of the call, address and port.
func peerAddress(ctx context.Context) string {
	if v, ok := ctx.Value(peerAddrKey).(string); ok {
		return v
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return ""
}

// peerAddrKey lets tests say which connection a call comes from.
const peerAddrKey ctxKey = "peeraddr"

func buildKeepSet(ctx context.Context, e sysEnv) keepSet {
	var k keepSet
	if !e.has("ss") {
		k.why = "ss (iproute2) is not installed, so what must stay reachable cannot be worked out"
		return k
	}
	out, err := fwRun(ctx, e, "ss", "-H", "-tulnp")
	if err != nil {
		k.why = "what the node listens on could not be read (" + firstLine(err.Error(), nil) + "), so what must stay reachable cannot be worked out"
		return k
	}
	seen := map[string]bool{}
	add := func(proto string, p portRange, why string) {
		key := proto + p.String()
		if !seen[key] {
			seen[key] = true
			k.entries = append(k.entries, keepEntry{proto, p, why})
		}
	}
	listeners := parseListening(out)
	if len(listeners) == 0 {
		k.why = "ss listed nothing that listens, which cannot be right for a node with an agent, so what must stay reachable cannot be worked out"
		return k
	}
	hasProcInfo := false
	for _, l := range listeners {
		if l.Process != "" {
			hasProcInfo = true
		}
	}
	if !hasProcInfo && len(listeners) > 0 {
		k.why = "ss did not name the programs that listen (it needs root), so what must stay reachable cannot be worked out"
		return k
	}
	for _, l := range listeners {
		if isLoopback(l.Address) {
			continue
		}
		if why, ok := keepProcesses[l.Process]; ok {
			add(l.Protocol, portRange{int(l.Port), int(l.Port)}, why)
		}
		if l.Port == 53 {
			add(l.Protocol, portRange{53, 53}, "DNS")
		}
	}
	// The port this call came in on and the one the agent was started with.
	if p := localPort(ctx); p > 0 {
		add("tcp", portRange{p, p}, "this agent")
	}
	if p := int(agentConfiguredPort.Load()); p > 0 {
		add("tcp", portRange{p, p}, "this agent")
	}
	// Every SSH session open now, on whatever port it came in.
	if sess, err := fwRun(ctx, e, "ss", "-H", "-tnp"); err == nil {
		for _, l := range lines(sess) {
			f := strings.Fields(l)
			if len(f) < 5 || !strings.EqualFold(f[0], "ESTAB") || processName(strings.Join(f[4:], " ")) != "sshd" {
				continue
			}
			if _, p := splitHostPort(f[3]); p > 0 {
				add("tcp", portRange{p, p}, "an open SSH session")
			}
		}
	}
	// K3s: the ports that nothing listens on until the cluster is in use, and its network.
	if _, err := os.Stat(e.fs.path("/etc/rancher/k3s")); err == nil || e.has("k3s") || k3sListening(listeners) {
		for _, p := range []portRange{{6443, 6443}, {9345, 9345}, {2379, 2380}, {10250, 10250}} {
			add("tcp", p, "K3s")
		}
		add("udp", portRange{8472, 8472}, "K3s (flannel)")
		add("udp", portRange{51820, 51821}, "K3s (WireGuard)")
		for _, i := range []string{"cni0", "flannel.1", "flannel-wg"} {
			if _, err := os.Stat(e.fs.path("/sys/class/net/" + i)); err == nil {
				k.ifaces = append(k.ifaces, i)
			}
		}
	}
	k.netboot, _ = detectNetboot(e.fs)
	sort.Slice(k.entries, func(i, j int) bool {
		if k.entries[i].proto != k.entries[j].proto {
			return k.entries[i].proto < k.entries[j].proto
		}
		return k.entries[i].ports.lo < k.entries[j].ports.lo
	})
	return k
}

func k3sListening(ls []*pb.ListeningPort) bool {
	for _, l := range ls {
		if strings.HasPrefix(l.Process, "k3s") {
			return true
		}
	}
	return false
}

// touching lists the entries a rule for these ports would touch.
func (k keepSet) touching(proto string, p portRange) []keepEntry {
	var hit []keepEntry
	for _, e := range k.entries {
		if e.proto == proto && e.ports.overlaps(p) {
			hit = append(hit, e)
		}
	}
	return hit
}

func (k keepSet) lines() []string {
	var out []string
	for _, e := range k.entries {
		out = append(out, e.String())
	}
	for _, i := range k.ifaces {
		out = append(out, "traffic arriving on "+i+" (the cluster network)")
	}
	return out
}

// ---- what the rules would let in ----

type reach struct {
	any     bool     // accepted from anywhere
	sources []string // accepted only from these
	blocked bool     // a rule that names a source drops some of it before an accept
	unclear bool     // a rule that could not be read (a service that was not resolved) may matter
}

// reachability walks the incoming rules in order, as ufw and firewalld's rich
// rules are evaluated, for one family, protocol and port.
func reachability(fw *pb.GetFirewallResponse, fam, proto string, port int) reach {
	var r reach
	famState := ""
	for _, f := range fw.Families {
		if f.Family == fam {
			famState = f.State
		}
	}
	for _, rule := range fw.Rules {
		if rule.Direction == "out" || (rule.Family != "" && rule.Family != "both" && rule.Family != fam) {
			continue
		}
		if rule.Protocol != "" && rule.Protocol != proto {
			continue
		}
		rs, ok := portList(rule.Port)
		if !ok {
			if rule.Port != "" {
				r.unclear = true
			}
			continue
		}
		hit := false
		for _, p := range rs {
			hit = hit || (p.lo <= port && port <= p.hi)
		}
		if rule.Port == "" || !hit {
			continue
		}
		switch rule.Action {
		case "allow", "limit":
			if rule.Source == "" {
				r.any = true
				return r
			}
			r.sources = append(r.sources, rule.Source)
		case "deny", "reject":
			if rule.Source == "" {
				return r // everything after this is shadowed
			}
			r.blocked = true
		}
	}
	// No rule decided: the default does. An inactive firewall or a default of allow lets it in.
	if !fw.Active || famState != stProtected {
		r.any = true
	}
	return r
}

// satisfies says whether after still lets in everything before did.
func (after reach) satisfies(before reach) bool {
	if after.blocked || after.unclear && !after.any {
		return false
	}
	if after.any {
		return true
	}
	if !before.any && len(before.sources) == 0 {
		return true // it was not reachable before, so there is nothing to keep
	}
	if before.any {
		return false
	}
	have := map[string]bool{}
	for _, s := range after.sources {
		have[s] = true
	}
	for _, s := range before.sources {
		if !have[s] {
			return false
		}
	}
	return true
}

// lockouts compares what each kept port allowed before with what the rules
// would allow after, for both families, and says what would be cut off.
func lockouts(k keepSet, before, after *pb.GetFirewallResponse) []string {
	var out []string
	for _, e := range k.entries {
		for _, fam := range []string{famV4, famV6} {
			// Test the ends of the range: a rule that covers part of it is not enough.
			for _, port := range []int{e.ports.lo, e.ports.hi} {
				b := reachability(before, fam, e.proto, port)
				a := reachability(after, fam, e.proto, port)
				if !a.satisfies(b) {
					label := map[string]string{famV4: "IPv4", famV6: "IPv6"}[fam]
					out = append(out, fmt.Sprintf("%s %s/%d (%s) would no longer be reachable", label, e.proto, port, e.why))
					break
				}
			}
		}
	}
	return out
}
