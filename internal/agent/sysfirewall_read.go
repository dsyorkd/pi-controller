package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// systemChainPrefix names the chains that Docker, Kubernetes and network
// plug-ins keep for themselves. Their rules are counted, not listed.
const systemChainPrefix = "DOCKER KUBE- CNI- cali- FLANNEL"

func isSystemChain(name string) bool {
	for _, p := range strings.Fields(systemChainPrefix) {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func isSystemTable(name string) bool {
	n := strings.ToLower(name)
	for _, p := range []string{"docker", "kube", "cni", "flannel", "calico", "cilium"} {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}

// ---- ufw ----

var (
	ufwDefault = regexp.MustCompile(`(?i)(\w+)\s+\((incoming|outgoing)\)`)
	ufwRule    = regexp.MustCompile(`^(\S.*?)\s{2,}(ALLOW|DENY|REJECT|LIMIT)(?: (IN|OUT|FWD))?\s+(.*)$`)
	ufwIPv6    = regexp.MustCompile(`(?m)^\s*IPV6\s*=\s*"?(yes|no)"?`)
)

func readUFW(ctx context.Context, e sysEnv, k kernelFW) *firewallRead {
	r := newRead()
	if !k.ipt4 && !k.nft {
		r.both(famState{state: stNotLoaded, detail: "ufw is installed but the kernel has no firewall loaded, so it filters nothing", layers: []string{"ufw: the kernel has no firewall loaded"}})
		return r
	}
	out, err := fwRun(ctx, e, "ufw", "status", "verbose")
	if err != nil {
		r.unreadable = fwFail("ufw", err)
		r.both(famState{state: stUnknown, detail: "ufw could not be read", layers: []string{"ufw: could not be read"}})
		return r
	}
	inRules, sawStatus, active, in := false, false, false, ""
	for _, l := range lines(out) {
		r.raw = append(r.raw, l)
		switch {
		case strings.HasPrefix(l, "Status:"):
			sawStatus = true
			active = strings.Contains(l, "active") && !strings.Contains(l, "inactive")
		case strings.HasPrefix(l, "Default:"):
			for _, m := range ufwDefault.FindAllStringSubmatch(l, -1) {
				if m[2] == "incoming" {
					in = policyWord(m[1])
				} else {
					r.out = policyWord(m[1])
				}
			}
		case strings.HasPrefix(l, "--"):
			inRules = true
		case inRules:
			if m := ufwRule.FindStringSubmatch(l); m != nil {
				v6 := strings.Contains(m[1], "(v6)") || strings.Contains(m[4], "(v6)")
				rule := &pb.FirewallRule{Text: l, Action: strings.ToLower(m[2]), Direction: strings.ToLower(m[3]), Family: famV4,
					Source: anywhereToEmpty(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[4]), "(v6)")))}
				if v6 {
					rule.Family = famV6
				}
				rule.Port, rule.Protocol = splitPortProto(strings.TrimSuffix(strings.TrimSpace(m[1]), " (v6)"))
				if rule.Direction == "" {
					rule.Direction = "in"
				}
				r.rules = append(r.rules, rule)
			}
		}
	}
	if !sawStatus {
		r.unreadable = "ufw printed no status line, so it could not be read"
		r.both(famState{state: stUnknown, detail: "ufw could not be read", layers: []string{"ufw: no status line"}})
		return r
	}
	r.active = active
	if !active {
		r.rules, r.raw = nil, nil
		r.both(famState{state: stOpen, detail: "ufw is installed but off", layers: []string{"ufw: inactive"}})
		return r
	}
	layer := "ufw: active, incoming " + map[string]string{"deny": "denied", "allow": "allowed"}[in] + " by default"
	v4 := famState{state: stOpen, in: in, layers: []string{layer}}
	if in == "deny" {
		v4.state = stProtected
	} else {
		v4.detail = "ufw's default for incoming traffic is not deny"
	}
	r.fam[famV4] = v4
	v6 := v4
	v6.layers = append([]string(nil), v4.layers...)
	b, err := os.ReadFile(e.fs.path("/etc/default/ufw"))
	switch m := ufwIPv6.FindStringSubmatch(string(b)); {
	case err != nil || m == nil:
		v6.state, v6.detail = stUnknown, "/etc/default/ufw could not be read, so whether ufw filters IPv6 is not known"
	case m[1] == "no":
		v6.state, v6.in, v6.detail = "", "", "IPV6=no in /etc/default/ufw, so ufw leaves IPv6 unfiltered" // the kernel's own rules decide
		v6.layers = append(v6.layers, "ufw: IPV6=no")
	}
	r.fam[famV6] = v6
	return r
}

// ---- firewalld ----

var virtualIface = regexp.MustCompile(`^(lo|docker\d*|br-.*|veth.*|cni.*|flannel.*|cali.*|weave|virbr.*|vxlan.*)$`)

type fdZone struct {
	name, target      string
	ifaces, sources   []string
	accepts           bool
	denies            bool
	external, trusted bool
}

func readFirewalld(ctx context.Context, e sysEnv) *firewallRead {
	r := newRead()
	out, err := fwRun(ctx, e, "firewall-cmd", "--state")
	var ee *exec.ExitError
	// 252 is "not running"; 36 is "no D-Bus", which is what firewall-cmd says when the daemon is not there.
	if err != nil && (strings.Contains(string(out), "not running") || errors.As(err, &ee) && (ee.ExitCode() == 252 || ee.ExitCode() == 36)) {
		r.both(famState{state: stOpen, detail: "firewalld is installed but not running", layers: []string{"firewalld: not running"}})
		return r
	}
	if err != nil {
		r.unreadable = fwFail("firewall-cmd", err)
		r.both(famState{state: stUnknown, detail: "firewalld could not be read", layers: []string{"firewalld: could not be read"}})
		return r
	}
	if !strings.Contains(string(out), "running") {
		r.both(famState{state: stOpen, detail: "firewalld is installed but not running", layers: []string{"firewalld: not running"}})
		return r
	}
	r.active = true
	act, err := fwRun(ctx, e, "firewall-cmd", "--get-active-zones")
	if err != nil {
		r.unreadable = fwFail("firewall-cmd", err)
		r.both(famState{state: stUnknown, detail: "the zones of firewalld could not be read", layers: []string{"firewalld: zones could not be read"}})
		return r
	}
	var names []string
	for _, l := range strings.Split(string(act), "\n") {
		if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "\t") {
			names = append(names, strings.Fields(l)[0])
		}
	}
	if len(names) == 0 {
		r.both(famState{state: stUnknown, detail: "firewalld is running but lists no active zone", layers: []string{"firewalld: no active zone"}})
		return r
	}
	var zones []fdZone
	for _, n := range names {
		list, err := fwRun(ctx, e, "firewall-cmd", "--zone="+n, "--list-all")
		if err != nil {
			r.unreadable = fwFail("firewall-cmd (zone "+n+")", err)
			r.both(famState{state: stUnknown, detail: "the zone " + n + " of firewalld could not be read", layers: []string{"firewalld: zone " + n + " could not be read"}})
			return r
		}
		z := parseZone(ctx, e, n, list, r)
		zones = append(zones, z)
	}
	var layers []string
	hasDeny, openZone := false, ""
	for _, z := range zones {
		layers = append(layers, fmt.Sprintf("firewalld zone %s: target %s", z.name, z.target))
		if z.denies {
			hasDeny = true
		}
		if z.accepts {
			r.other = append(r.other, fmt.Sprintf("firewalld zone %s accepts all incoming traffic (%s)%s.", z.name, ternary(z.trusted, "zone trusted", "target ACCEPT"), ternary(len(z.ifaces) > 0, " on "+strings.Join(z.ifaces, ", "), ternary(len(z.sources) > 0, " from "+strings.Join(z.sources, ", "), ""))))
			if z.external {
				openZone = z.name
			}
		}
	}
	st := famState{state: stProtected, in: "deny", layers: layers}
	switch {
	case openZone != "":
		st.state, st.in, st.detail = stOpen, "allow", "the firewalld zone "+openZone+" accepts everything that reaches it"
	case !hasDeny:
		st.state, st.in, st.detail = stOpen, "allow", "no active firewalld zone denies incoming traffic by default"
	}
	r.both(st)
	return r
}

func ternary(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func parseZone(ctx context.Context, e sysEnv, name string, list []byte, r *firewallRead) fdZone {
	z := fdZone{name: name, target: "default"}
	for _, l := range lines(list) {
		r.raw = append(r.raw, l)
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "rule ") { // the rich rules are listed one to a line under "rich rules:"
			rule := &pb.FirewallRule{Text: t, Action: richAction(t), Direction: "in", Zone: name}
			if m := richPort.FindStringSubmatch(t); m != nil {
				rule.Port, rule.Protocol = m[1], m[2]
			}
			if m := richSource.FindStringSubmatch(t); m != nil {
				rule.Source = m[1]
			}
			if m := richFamily.FindStringSubmatch(t); m != nil {
				rule.Family = m[1]
			}
			r.rules = append(r.rules, rule)
			continue
		}
		key, val, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "target":
			z.target = val
			switch strings.ToUpper(strings.Trim(val, "%")) {
			case "ACCEPT":
				z.accepts = true
			default:
				z.denies = true // default, REJECT and DROP all refuse what no rule allows
			}
		case "interfaces":
			z.ifaces = strings.Fields(val)
		case "sources":
			z.sources = strings.Fields(val)
		case "services":
			for _, s := range strings.Fields(val) {
				ports := serviceRules(ctx, e, s)
				if len(ports) == 0 { // could not be resolved: keep the name
					r.rules = append(r.rules, &pb.FirewallRule{Text: "service " + s, Action: "allow", Port: s, Direction: "in", Zone: name})
					continue
				}
				for _, pp := range ports {
					port, proto := splitPortProto(pp)
					r.rules = append(r.rules, &pb.FirewallRule{Text: "service " + s, Action: "allow", Port: port, Protocol: proto, Direction: "in", Zone: name})
				}
			}
		case "ports":
			for _, p := range strings.Fields(val) {
				port, proto := splitPortProto(p)
				r.rules = append(r.rules, &pb.FirewallRule{Text: "port " + p, Action: "allow", Port: port, Protocol: proto, Direction: "in", Zone: name})
			}
		}
	}
	if name == "trusted" {
		z.accepts, z.denies, z.trusted = true, false, true
	}
	// An accepting zone only matters outside the node when it covers a real interface.
	for _, i := range z.ifaces {
		if !virtualIface.MatchString(i) {
			z.external = true
		}
	}
	return z
}

var (
	richPort   = regexp.MustCompile(`port port="([^"]+)" protocol="(tcp|udp)"`)
	richSource = regexp.MustCompile(`source address="([^"]+)"`)
	richFamily = regexp.MustCompile(`family="(ipv4|ipv6)"`)
)

// serviceRules says which ports a firewalld service opens ("22/tcp").
func serviceRules(ctx context.Context, e sysEnv, name string) []string {
	out, err := fwRun(ctx, e, "firewall-cmd", "--permanent", "--service="+name, "--get-ports")
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func richAction(t string) string {
	switch {
	case strings.HasSuffix(t, "accept"):
		return "allow"
	case strings.HasSuffix(t, "reject"):
		return "reject"
	case strings.HasSuffix(t, "drop"):
		return "deny"
	}
	return "other"
}

// ---- iptables ----

var (
	iptPolicy  = regexp.MustCompile(`^-P (\w+) (\w+)`)
	iptRule    = regexp.MustCompile(`^-A (\S+) (.*)$`)
	iptNewCh   = regexp.MustCompile(`^-N (\S+)`)
	iptProto   = regexp.MustCompile(`-p (\w+)`)
	iptDport   = regexp.MustCompile(`--dports? (\S+)`)
	iptSrc     = regexp.MustCompile(`(?:^| )-s (\S+)`)
	iptDst     = regexp.MustCompile(`(?:^| )-d (\S+)`)
	iptJump    = regexp.MustCompile(`-j (\S+)`)
	iptToDest  = regexp.MustCompile(`--to-destination (\S+)`)
	iptComment = regexp.MustCompile(`--comment (?:"([^"]*)"|(\S+))`)
	// A last rule that drops everything it sees: no match of any kind before the jump.
	iptCatchAll = regexp.MustCompile(`^-j (DROP|REJECT)( --reject-with \S+)?$`)
)

// iptReady says whether the kernel has what the tool would read. A tool run
// against nothing loaded would make the kernel load the module.
func iptReady(ctx context.Context, e sysEnv, k kernelFW, bin string) bool {
	have := k.ipt4
	if bin == "ip6tables" {
		have = k.ipt6
	}
	out, err := fwRun(ctx, e, bin, "--version")
	switch {
	case err == nil && strings.Contains(string(out), "nf_tables"):
		return k.nft
	case err == nil && strings.Contains(string(out), "legacy"):
		return have
	}
	return have || k.nft
}

func readIptables(ctx context.Context, e sysEnv, k kernelFW) *firewallRead {
	r := newRead()
	for _, f := range []struct{ fam, bin, label string }{{famV4, "iptables", "IPv4"}, {famV6, "ip6tables", "IPv6"}} {
		have := k.ipt4
		if f.fam == famV6 {
			have = k.ipt6
		}
		switch {
		case !e.has(f.bin) && !have && !k.nft:
			r.fam[f.fam] = famState{state: stNotLoaded, detail: "the kernel has no " + f.label + " firewall loaded", layers: []string{f.bin + ": the kernel has none loaded"}}
			continue
		case !e.has(f.bin):
			r.unreadable = appendSentence(r.unreadable, f.bin+" is not installed, so the "+f.label+" rules could not be read")
			r.fam[f.fam] = famState{state: stUnknown, detail: f.bin + " is not installed, so the " + f.label + " rules could not be read", layers: []string{f.bin + ": not installed"}}
			continue
		case !iptReady(ctx, e, k, f.bin):
			r.fam[f.fam] = famState{state: stNotLoaded, detail: "the kernel has no " + f.label + " firewall loaded", layers: []string{f.bin + ": the kernel has none loaded"}}
			continue
		}
		out, err := fwRun(ctx, e, f.bin, "-S")
		if err != nil {
			r.unreadable = appendSentence(r.unreadable, fwFail(f.bin, err))
			r.fam[f.fam] = famState{state: stUnknown, detail: f.bin + " could not be read", layers: []string{f.bin + ": could not be read"}}
			continue
		}
		st, active := r.parseIptables(f.fam, f.bin, f.label, out)
		r.fam[f.fam] = st
		r.active = r.active || active
		if nat, err := fwRun(ctx, e, f.bin, "-t", "nat", "-S"); err != nil {
			r.unreadable = appendSentence(r.unreadable, fwFail(f.bin+" -t nat", err)+", so the ports Docker and Kubernetes publish could not be listed")
		} else {
			r.exposed = append(r.exposed, parseNatExposed(f.fam, nat)...)
		}
	}
	return r
}

func appendSentence(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func (r *firewallRead) parseIptables(fam, bin, label string, out []byte) (famState, bool) {
	policy, active := "", false
	userChain := map[string]bool{}
	var lastInput string
	inputRules := 0
	acceptsAll := false
	for _, l := range lines(out) {
		if fam == famV4 {
			r.raw = append(r.raw, l)
		}
		if m := iptPolicy.FindStringSubmatch(l); m != nil {
			switch m[1] {
			case "INPUT":
				policy = policyWord(m[2])
			case "OUTPUT":
				if fam == famV4 {
					r.out = policyWord(m[2])
				}
			}
			continue
		}
		if m := iptNewCh.FindStringSubmatch(l); m != nil {
			if !isSystemChain(m[1]) {
				userChain[m[1]] = true
			}
			continue
		}
		m := iptRule.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if m[1] != "INPUT" {
			r.hidden++
			continue
		}
		inputRules++
		lastInput = m[2]
		if m[2] == "-j ACCEPT" { // nothing is matched before the jump: everything that gets here is let in
			acceptsAll = true
		}
		if strings.Contains(m[2], "-j KUBE-") || strings.Contains(m[2], "-j DOCKER") {
			r.hidden++
			continue
		}
		rule := &pb.FirewallRule{Text: l, Direction: "in", Action: "other", Family: fam}
		if j := iptJump.FindStringSubmatch(m[2]); j != nil {
			switch j[1] {
			case "ACCEPT":
				rule.Action = "allow"
			case "DROP":
				rule.Action = "deny"
			case "REJECT":
				rule.Action = "reject"
			}
		}
		if p := iptProto.FindStringSubmatch(m[2]); p != nil {
			rule.Protocol = p[1]
		}
		if p := iptDport.FindStringSubmatch(m[2]); p != nil {
			rule.Port = p[1]
		}
		if s := iptSrc.FindStringSubmatch(m[2]); s != nil {
			rule.Source = s[1]
		}
		r.rules = append(r.rules, rule)
		active = active || rule.Action == "deny" || rule.Action == "reject"
	}
	catchAll := inputRules > 0 && iptCatchAll.MatchString(lastInput)
	st := famState{in: policy}
	switch {
	case acceptsAll:
		st.state, st.in = stOpen, "allow"
		st.layers = []string{fmt.Sprintf("%s: INPUT has a rule that accepts everything, %d rules", bin, inputRules)}
		st.detail = "the " + label + " INPUT chain has a rule that accepts everything"
	case policy == "deny":
		st.state = stProtected
		st.layers = []string{fmt.Sprintf("%s: INPUT policy drop, %d rules", bin, inputRules)}
		active = true
	case catchAll:
		st.state, st.in = stProtected, "deny"
		st.layers = []string{fmt.Sprintf("%s: INPUT ends with a rule that drops everything else, %d rules", bin, inputRules)}
		active = true
	default:
		st.state, st.in = stOpen, "allow"
		st.layers = []string{fmt.Sprintf("%s: INPUT policy accept, %d rules", bin, inputRules)}
		st.detail = "the " + label + " INPUT chain accepts by default"
		if active {
			st.detail += " (its drop rules only block what they name)"
		}
	}
	return st, active
}

// parseNatExposed lists the ports Docker, Kubernetes and the container
// network publish in the nat table: traffic to them is rewritten before the
// INPUT chain sees it, so the node's own rules do not apply.
func parseNatExposed(fam string, out []byte) []*pb.ExposedPort {
	var res []*pb.ExposedPort
	for _, l := range lines(out) {
		m := iptRule.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		chain, rest := m[1], m[2]
		via := ""
		switch {
		case strings.HasPrefix(chain, "DOCKER"):
			via = "docker"
		case chain == "KUBE-NODEPORTS":
			via = "kubernetes"
		case strings.HasPrefix(chain, "CNI-DN-") || strings.HasPrefix(chain, "CNI-HOSTPORT"):
			via = "cni"
		default:
			continue
		}
		dp := iptDport.FindStringSubmatch(rest)
		pr := iptProto.FindStringSubmatch(rest)
		j := iptJump.FindStringSubmatch(rest)
		if dp == nil || pr == nil || j == nil {
			continue
		}
		x := &pb.ExposedPort{Protocol: pr[1], Port: dp[1], Via: via, Family: fam}
		if s := iptSrc.FindStringSubmatch(rest); s != nil {
			x.Source = s[1]
		}
		if d := iptDst.FindStringSubmatch(rest); d != nil {
			x.Bind = d[1]
		}
		switch {
		case via == "kubernetes":
			x.Target = "a Kubernetes service"
			if c := iptComment.FindStringSubmatch(rest); c != nil {
				x.Target = "the Kubernetes service " + strings.TrimSpace(c[1]+c[2])
			}
		case j[1] == "DNAT":
			if t := iptToDest.FindStringSubmatch(rest); t != nil {
				x.Target = t[1]
			}
		default:
			continue
		}
		res = append(res, x)
	}
	return res
}

// ---- nftables ----

type nftChain struct {
	family, table, name string
	hook, policy        string
	rules               []string
}

var (
	nftHook   = regexp.MustCompile(`\bhook (\w+)`)
	nftPolicy = regexp.MustCompile(`\bpolicy (\w+)`)
	nftRule   = regexp.MustCompile(`^\s*(?:ip6? saddr (\S+) )?(tcp|udp) dport (\{[^}]*\}|\d+(?:-\d+)?).*?\b(accept|drop|reject)\b`)
	nftAccept = regexp.MustCompile(`^(?:counter(?: packets \d+ bytes \d+)?\s+)?accept$`)
	nftCatch  = regexp.MustCompile(`^(?:counter(?: packets \d+ bytes \d+)?\s+)?(drop|reject)\b`)
	nftDNAT   = regexp.MustCompile(`(tcp|udp) dport (\d+(?:-\d+)?)\b.*\bdnat(?: ip6?)? to (\S+)`)
)

func parseNft(out []byte) (chains []*nftChain, tables []string) {
	depth := 0
	var tfam, tname string
	var ch *nftChain
	for _, l := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		opens, closes := strings.Count(t, "{"), strings.Count(t, "}")
		switch {
		case depth == 0 && strings.HasPrefix(t, "table "):
			f := strings.Fields(t)
			if len(f) >= 3 {
				tfam, tname = f[1], f[2]
				tables = append(tables, tfam+" "+tname)
			}
		case depth == 1 && strings.HasPrefix(t, "chain "):
			f := strings.Fields(t)
			if len(f) >= 2 {
				ch = &nftChain{family: tfam, table: tname, name: f[1]}
				chains = append(chains, ch)
			}
		case depth == 2 && ch != nil && t != "}":
			if strings.HasPrefix(t, "type ") {
				if m := nftHook.FindStringSubmatch(t); m != nil {
					ch.hook = m[1]
				}
				if m := nftPolicy.FindStringSubmatch(t); m != nil {
					ch.policy = m[1]
				}
			} else {
				ch.rules = append(ch.rules, t)
			}
		}
		depth += opens - closes
		if depth <= 1 {
			ch = nil
		}
	}
	return chains, tables
}

func readNft(ctx context.Context, e sysEnv, k kernelFW) *firewallRead {
	r := newRead()
	if !k.nft {
		r.both(famState{state: stNotLoaded, detail: "the kernel has no nftables loaded", layers: []string{"nftables: the kernel has none loaded"}})
		return r
	}
	out, err := fwRun(ctx, e, "nft", "list", "ruleset")
	if err != nil {
		r.unreadable = fwFail("nft", err)
		r.both(famState{state: stUnknown, detail: "nft could not be read", layers: []string{"nftables: could not be read"}})
		return r
	}
	chains, tables := parseNft(out)
	for _, l := range lines(out) {
		r.raw = append(r.raw, l)
	}
	type verdict struct {
		protected bool
		layers    []string
		accepting []string
	}
	v := map[string]*verdict{famV4: {}, famV6: {}}
	for _, c := range chains {
		sys := isSystemTable(c.table) || isSystemChain(c.name)
		for _, l := range c.rules {
			if m := nftDNAT.FindStringSubmatch(l); m != nil {
				via := ""
				switch {
				case strings.Contains(strings.ToLower(c.table), "docker") || strings.HasPrefix(c.name, "DOCKER"):
					via = "docker"
				case strings.Contains(strings.ToLower(c.table), "kube") || strings.HasPrefix(c.name, "KUBE"):
					via = "kubernetes"
				case strings.Contains(strings.ToLower(c.table), "cni"):
					via = "cni"
				}
				fam := famV4
				if c.family == "ip6" {
					fam = famV6
				}
				r.exposed = append(r.exposed, &pb.ExposedPort{Protocol: m[1], Port: m[2], Target: m[3], Via: via, Family: fam})
			}
		}
		if c.hook != "input" || (c.family != "ip" && c.family != "ip6" && c.family != "inet") {
			r.hidden += len(c.rules)
			continue
		}
		catchAll := len(c.rules) > 0 && nftCatch.MatchString(c.rules[len(c.rules)-1])
		acceptsAll := false
		for _, l := range c.rules {
			acceptsAll = acceptsAll || nftAccept.MatchString(l)
		}
		prot := (c.policy == "drop" || catchAll) && !acceptsAll
		desc := fmt.Sprintf("nftables %s %s %s: policy %s, %d rules", c.family, c.table, c.name, ternary(c.policy == "", "accept", c.policy), len(c.rules))
		if catchAll && c.policy != "drop" {
			desc += ", ending in a rule that drops everything else"
		}
		if acceptsAll {
			desc += ", with a rule that accepts everything"
		}
		for _, f := range []string{famV4, famV6} {
			if (c.family == "ip" && f != famV4) || (c.family == "ip6" && f != famV6) {
				continue
			}
			vv := v[f]
			vv.layers = append(vv.layers, desc)
			if prot {
				vv.protected = true
			} else if !sys {
				vv.accepting = append(vv.accepting, c.family+" "+c.table+" "+c.name)
			}
		}
		if sys {
			r.hidden += len(c.rules)
			continue
		}
		for _, l := range c.rules {
			if m := nftRule.FindStringSubmatch(l); m != nil {
				act := map[string]string{"accept": "allow", "drop": "deny", "reject": "reject"}[m[4]]
				fam := "both"
				switch c.family {
				case "ip":
					fam = famV4
				case "ip6":
					fam = famV6
				}
				r.rules = append(r.rules, &pb.FirewallRule{Text: l, Action: act, Protocol: m[2], Port: strings.Trim(strings.ReplaceAll(m[3], " ", ""), "{}"), Source: m[1], Direction: "in", Family: fam})
				r.active = r.active || act != "allow"
			} else {
				r.hidden++
			}
		}
	}
	for _, f := range []string{famV4, famV6} {
		vv := v[f]
		label := map[string]string{famV4: "IPv4", famV6: "IPv6"}[f]
		st := famState{layers: vv.layers}
		switch {
		case vv.protected:
			st.state, st.in = stProtected, "deny"
			if len(vv.accepting) > 0 {
				r.other = appendUnique(r.other, "nftables: "+strings.Join(vv.accepting, ", ")+" accepts by default; a drop in another table still applies, so "+label+" stays protected, but check that this is meant.")
			}
		default:
			st.state, st.in = stOpen, "allow"
			if len(vv.layers) == 0 {
				st.in = ""
				st.detail = "nftables has no input chain for " + label
			} else {
				st.detail = "the nftables input chains for " + label + " accept by default (" + strings.Join(vv.accepting, ", ") + ")"
			}
		}
		r.fam[f] = st
		if st.state == stProtected {
			r.active = true
		}
	}
	for _, t := range tables {
		if strings.Contains(t, "kube-proxy") {
			r.other = appendUnique(r.other, "Kubernetes runs kube-proxy in nftables mode: the ports of its NodePort services are kept in sets and are not listed here.")
		}
	}
	return r
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}
