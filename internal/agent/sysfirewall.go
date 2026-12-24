package agent

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The firewall view is read only: it names the tool in control, its default
// policies and rules, and what is listening, so a person can see what is
// reachable before anything is changed.
//
// It is careful about what it calls protected. A family (IPv4 or IPv6) is
// protected only when incoming traffic is denied unless a rule allows it; a
// drop rule under an accepting default protects nothing else. Each family is
// judged alone, every table that applies is read, and whatever could not be
// read is "unknown", never "fine". Reading must not load kernel modules, so
// the kernel is asked first and a firewall that is not there is reported as
// such without running the tool.

const (
	maxFirewallRaw   = 300
	maxFirewallRules = 200
	maxListening     = 200
	maxExposed       = 100
	firewallCmdWait  = 8 * time.Second
	backendNone      = "none"
	backendUFW       = "ufw"
	backendFirewalld = "firewalld"
	backendNftables  = "nftables"
	backendIptables  = "iptables"

	stProtected = "protected"
	stOpen      = "open"
	stUnknown   = "unknown"
	stNotLoaded = "not_loaded"

	famV4 = "ipv4"
	famV6 = "ipv6"
)

// famState is what one layer (a tool or a table) says about one family.
type famState struct {
	state  string
	in     string
	detail string
	layers []string
}

type firewallRead struct {
	active     bool
	out        string
	fam        map[string]famState
	rules      []*pb.FirewallRule
	raw        []string
	other      []string // notes about what was left out
	hidden     int
	exposed    []*pb.ExposedPort
	unreadable string // why the tool could not be read, empty when it could
}

func newRead() *firewallRead {
	return &firewallRead{fam: map[string]famState{}}
}

func (r *firewallRead) both(s famState) { r.fam[famV4], r.fam[famV6] = s, s }

// kernelFW says which firewall parts the kernel has right now. They are asked
// of the kernel before any tool runs, because running iptables or nft with
// nothing loaded makes the kernel load the module.
type kernelFW struct {
	ipt4, ipt6, nft bool
}

func probeKernel(e sysEnv) kernelFW {
	exists := func(p string) bool { _, err := os.Stat(e.fs.path(p)); return err == nil }
	k := kernelFW{ipt4: exists("/proc/net/ip_tables_names"), ipt6: exists("/proc/net/ip6_tables_names")}
	k.nft = exists("/sys/module/nf_tables") || kernelConfigHas(e, "CONFIG_NF_TABLES=y")
	return k
}

// kernelConfigHas finds out whether something is built into the kernel rather
// than loaded as a module, from the config the kernel keeps or ships.
func kernelConfigHas(e sysEnv, line string) bool {
	if f, err := os.Open(e.fs.path("/proc/config.gz")); err == nil {
		defer f.Close()
		if zr, err := gzip.NewReader(f); err == nil {
			if b, err := io.ReadAll(io.LimitReader(zr, 4<<20)); err == nil {
				return strings.Contains("\n"+string(b), "\n"+line+"\n")
			}
		}
	}
	if rel, err := os.ReadFile(e.fs.path("/proc/sys/kernel/osrelease")); err == nil {
		if b, err := os.ReadFile(e.fs.path("/boot/config-" + strings.TrimSpace(string(rel)))); err == nil {
			return strings.Contains("\n"+string(b), "\n"+line+"\n")
		}
	}
	return false
}

func collectFirewall(ctx context.Context, e sysEnv) *pb.GetFirewallResponse {
	resp := &pb.GetFirewallResponse{Backend: backendNone}
	for _, tool := range []string{"ufw", "firewall-cmd", "nft", "iptables"} {
		if e.has(tool) {
			resp.Installed = append(resp.Installed, tool)
		}
	}
	k := probeKernel(e)
	reads := map[string]*firewallRead{}
	if e.has("ufw") {
		reads[backendUFW] = readUFW(ctx, e, k)
	}
	if e.has("firewall-cmd") {
		reads[backendFirewalld] = readFirewalld(ctx, e)
	}
	if e.has("iptables") || e.has("ip6tables") {
		reads[backendIptables] = readIptables(ctx, e, k)
	}
	if e.has("nft") {
		reads[backendNftables] = readNft(ctx, e, k)
	}
	// The manager that is filtering is the one in control; ufw and firewalld
	// sit above iptables and nftables, which they write to.
	var activeManagers []string
	for _, b := range []string{backendUFW, backendFirewalld} {
		if r := reads[b]; r != nil && r.active {
			activeManagers = append(activeManagers, b)
		}
	}
	chosen := backendNone
	switch {
	case len(activeManagers) > 0:
		chosen = activeManagers[0]
	case reads[backendIptables] != nil && reads[backendIptables].active:
		chosen = backendIptables
	case reads[backendNftables] != nil && reads[backendNftables].active:
		chosen = backendNftables
	}
	if len(activeManagers) > 1 {
		resp.Warnings = append(resp.Warnings, "More than one firewall manager is active ("+strings.Join(activeManagers, " and ")+"). They can overwrite each other; keep one.")
	}
	if r := reads[chosen]; r != nil {
		resp.Active, resp.DefaultOutgoing = r.active, r.out
		resp.Rules, resp.Raw = r.rules, r.raw
		resp.HiddenRules = int32(min(r.hidden, 1<<30))
		resp.Warnings = append(resp.Warnings, r.other...)
	} else if len(resp.Installed) == 0 {
		resp.Warnings = append(resp.Warnings, "No firewall tool is installed (ufw, firewalld, nftables or iptables), so every port this node listens on is reachable from its network.")
	} else {
		resp.Warnings = append(resp.Warnings, "A firewall tool is installed but nothing is filtering traffic, so every port this node listens on is reachable from its network.")
	}
	for _, name := range []string{backendUFW, backendFirewalld, backendIptables, backendNftables} {
		r := reads[name]
		if r == nil {
			continue
		}
		if r.unreadable != "" {
			resp.Warnings = append(resp.Warnings, r.unreadable)
		}
		if name == backendIptables || name == backendNftables {
			resp.Exposed = append(resp.Exposed, r.exposed...)
		}
	}
	resp.Exposed = dedupeExposed(resp.Exposed)
	resp.Backend = chosen
	judgeFamilies(resp, reads)
	for _, x := range resp.Exposed {
		resp.Warnings = append(resp.Warnings, exposedWarning(x))
	}
	if len(resp.Rules) > maxFirewallRules {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("%d more rules are not shown.", len(resp.Rules)-maxFirewallRules))
		resp.Rules, resp.Truncated = resp.Rules[:maxFirewallRules], true
	}
	if len(resp.Raw) > maxFirewallRaw {
		resp.Raw, resp.Truncated = resp.Raw[:maxFirewallRaw], true
	}
	if len(resp.Exposed) > maxExposed {
		resp.Exposed, resp.Truncated = resp.Exposed[:maxExposed], true
	}
	if resp.HiddenRules > 0 {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("%d rules in other chains are not listed here (your own chains, Docker, Kubernetes or a network plug-in).", resp.HiddenRules))
	}
	if e.has("ss") {
		resp.Listening = readListening(ctx, e)
	} else {
		resp.Warnings = append(resp.Warnings, "ss (iproute2) is not installed, so what the node listens on could not be listed.")
	}
	return resp
}

// judgeFamilies puts the layers together: a family is protected when any layer
// that applies to it drops by default (a drop in one table wins over an accept
// in another), unknown when something could not be read and nothing protects
// it, and open otherwise. Green needs both families.
func judgeFamilies(resp *pb.GetFirewallResponse, reads map[string]*firewallRead) {
	// The manager in control (ufw or firewalld) knows its own zones and defaults, which a
	// reading of the kernel's chains cannot see: a zone that accepts everything sits behind a
	// chain that ends in a reject. Its word decides, and the kernel must agree when it can be read.
	var manager *firewallRead
	if resp.Backend == backendUFW || resp.Backend == backendFirewalld {
		manager = reads[resp.Backend]
	}
	var states []string
	for _, f := range []string{famV4, famV6} {
		fam := &pb.FirewallFamily{Family: f, State: stOpen}
		anyProtected, anyUnknown, anyAllow, anyDeny := false, false, false, false
		kernelProt, kernelUnknown, kernelLayers := false, false, 0
		layersRead, notLoaded := 0, 0
		var details []string
		for _, name := range []string{backendUFW, backendFirewalld, backendIptables, backendNftables} {
			r := reads[name]
			if r == nil {
				continue
			}
			s, ok := r.fam[f]
			if !ok {
				continue
			}
			fam.Layers = append(fam.Layers, s.layers...)
			if s.detail != "" {
				details = append(details, s.detail)
			}
			if s.state == "" { // the layer makes no claim; the kernel decides
				continue
			}
			isKernel := name == backendIptables || name == backendNftables
			if isKernel && s.state != stNotLoaded {
				kernelLayers++
			}
			layersRead++
			switch s.state {
			case stProtected:
				anyProtected = true
				kernelProt = kernelProt || isKernel
			case stUnknown:
				anyUnknown = true
				kernelUnknown = kernelUnknown || isKernel
			case stNotLoaded:
				notLoaded++
			}
			switch s.in {
			case "deny":
				anyDeny = true
			case "allow":
				anyAllow = true
			}
		}
		ms := ""
		if manager != nil {
			ms = manager.fam[f].state
		}
		switch {
		case ms == stOpen || ms == stNotLoaded:
			fam.State = stOpen
		case ms == stUnknown:
			fam.State = stUnknown
		case ms == stProtected && !kernelProt && kernelLayers > 0 && !kernelUnknown:
			fam.State = stOpen
			details = append(details, resp.Backend+" says incoming traffic is denied, but the kernel's rules accept it")
		case ms == stProtected && !kernelProt && kernelUnknown:
			fam.State = stUnknown
		case ms == stProtected, anyProtected:
			fam.State = stProtected
		case anyUnknown:
			fam.State = stUnknown
		case layersRead > 0 && notLoaded == layersRead:
			fam.State = stNotLoaded
		}
		switch {
		case anyDeny && fam.State == stProtected:
			fam.DefaultIncoming = "deny"
		case anyAllow || fam.State == stOpen:
			fam.DefaultIncoming = "allow"
		}
		if fam.State != stProtected { // what protects it is in the layers; the reasons matter only when it does not
			fam.Detail = strings.Join(details, "; ")
		}
		if (fam.State == stOpen || fam.State == stNotLoaded) && fam.Detail == "" {
			fam.Detail = "nothing filters incoming traffic"
		}
		resp.Families = append(resp.Families, fam)
		states = append(states, strings.Replace(fam.State, stNotLoaded, stOpen, 1))
		label := map[string]string{famV4: "IPv4", famV6: "IPv6"}[f]
		switch fam.State {
		case stOpen, stNotLoaded:
			resp.Warnings = append(resp.Warnings, label+" is open: "+fam.Detail+".")
		case stUnknown:
			resp.Warnings = append(resp.Warnings, label+" could not be checked, so it is not reported as protected: "+fam.Detail+".")
		}
	}
	switch {
	case states[0] == stProtected && states[1] == stProtected:
		resp.Verdict = "protected"
	case states[0] == stProtected || states[1] == stProtected:
		resp.Verdict = "partly"
	case states[0] == stUnknown || states[1] == stUnknown:
		resp.Verdict = stUnknown
	default:
		resp.Verdict = stOpen
	}
	resp.DefaultIncoming = ""
	switch {
	case famOf(resp, famV4).GetDefaultIncoming() == "allow" || famOf(resp, famV6).GetDefaultIncoming() == "allow":
		resp.DefaultIncoming = "allow"
	case resp.Verdict == "protected":
		resp.DefaultIncoming = "deny"
	}
	if resp.DefaultIncoming == "allow" {
		resp.Warnings = append(resp.Warnings, "Incoming traffic is allowed by default: a port that no rule blocks is reachable. One drop rule does not change that.")
	}
}

func famOf(resp *pb.GetFirewallResponse, f string) *pb.FirewallFamily {
	for _, x := range resp.Families {
		if x.Family == f {
			return x
		}
	}
	return nil
}

func exposedWarning(x *pb.ExposedPort) string {
	who := map[string]string{"docker": "Docker", "kubernetes": "Kubernetes", "cni": "A container network"}[x.Via]
	if who == "" {
		who = "A NAT rule"
	}
	from := "anyone"
	if x.Source != "" {
		from = x.Source
	}
	on := ""
	if x.Bind != "" {
		on = " on " + x.Bind
	}
	return fmt.Sprintf("%s publishes %s %s%s to %s for %s, ahead of the rules listed here.", who, x.Protocol, x.Port, on, x.Target, from)
}

func dedupeExposed(in []*pb.ExposedPort) []*pb.ExposedPort {
	seen := map[string]bool{}
	var out []*pb.ExposedPort
	for _, x := range in {
		k := strings.Join([]string{x.Protocol, x.Port, x.Target, x.Source, x.Bind, x.Via, x.Family}, "|")
		if !seen[k] {
			seen[k] = true
			out = append(out, x)
		}
	}
	return out
}

func fwRun(ctx context.Context, e sysEnv, name string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, firewallCmdWait)
	defer cancel()
	return e.run(cctx, name, args...)
}

// fwFail turns a failed command into the words for "could not tell". Output
// that was cut off, or a command that failed, is never taken as complete.
func fwFail(tool string, err error) string {
	if errors.Is(err, errOutputTruncated) {
		return tool + " printed more than can be read here, so its rules could not be read completely"
	}
	return tool + " did not answer (it needs root): " + err.Error()
}

func lines(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func policyWord(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "allow", "accept":
		return "allow"
	case "deny", "drop", "reject":
		return "deny"
	}
	return ""
}

func anywhereToEmpty(s string) string {
	if strings.HasPrefix(strings.ToLower(s), "anywhere") {
		return ""
	}
	return s
}

var portProto = regexp.MustCompile(`^(\d+(?:[:-]\d+)?(?:,\d+(?:[:-]\d+)?)*)(?:/(tcp|udp))?$`)

// splitPortProto reads "22/tcp", "8000:8100/udp" or "22"; anything else (a
// service name, "Anywhere") is left whole as the port.
func splitPortProto(s string) (port, proto string) {
	if m := portProto.FindStringSubmatch(s); m != nil {
		return m[1], m[2]
	}
	if strings.EqualFold(s, "anywhere") {
		return "", ""
	}
	return s, ""
}

// readListening lists what accepts connections: "ss -H -tulnp".
func readListening(ctx context.Context, e sysEnv) []*pb.ListeningPort {
	out, err := fwRun(ctx, e, "ss", "-H", "-tulnp")
	if err != nil && len(out) == 0 {
		return nil
	}
	return parseListening(out)
}

func parseListening(out []byte) []*pb.ListeningPort {
	var res []*pb.ListeningPort
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) < 5 {
			continue
		}
		proto := f[0]
		if proto != "tcp" && proto != "udp" {
			continue
		}
		addr, port := splitHostPort(f[4])
		if port == 0 {
			continue
		}
		lp := &pb.ListeningPort{Protocol: proto, Address: addr, Port: int32(port)}
		if len(f) > 6 {
			lp.Process = processName(strings.Join(f[6:], " "))
		}
		res = append(res, lp)
		if len(res) >= maxListening {
			break
		}
	}
	return res
}

var procName = regexp.MustCompile(`users:\(\("([^"]+)"`)

func processName(s string) string {
	if m := procName.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// splitHostPort splits "0.0.0.0:22", "[::]:22", "*:68" and "127.0.0.53%lo:53".
func splitHostPort(s string) (string, int) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return s, 0
	}
	port, err := strconv.ParseUint(s[i+1:], 10, 16) // a port is 16 bits
	if err != nil {
		return s, 0
	}
	return strings.Trim(s[:i], "[]"), int(port)
}

// GetFirewall reads the node's firewall and what is listening. It changes nothing.
func (s *AgentService) GetFirewall(ctx context.Context, _ *pb.GetFirewallRequest) (*pb.GetFirewallResponse, error) {
	return collectFirewall(ctx, realSysEnv()), nil
}
