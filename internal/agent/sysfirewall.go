package agent

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The firewall view is read only: it names the tool in control, its default
// policies and rules, and what is listening, so a person can see what is
// reachable before anything is changed. Docker and Kubernetes add chains of
// their own; those are left out of the rules and said so.

const (
	maxFirewallRaw    = 300
	maxFirewallRules  = 200
	maxListening      = 200
	firewallCmdWait   = 8 * time.Second
	backendNone       = "none"
	backendUFW        = "ufw"
	backendFirewalld  = "firewalld"
	backendNftables   = "nftables"
	backendIptables   = "iptables"
	systemChainPrefix = "DOCKER KUBE- CNI- cali- FLANNEL"
)

type firewallRead struct {
	active     bool
	in, out    string
	rules      []*pb.FirewallRule
	raw        []string
	other      []string // notes about what was left out
	cmdFailed  string
	hasSysRule bool
}

func collectFirewall(ctx context.Context, e sysEnv) *pb.GetFirewallResponse {
	resp := &pb.GetFirewallResponse{Backend: backendNone}
	for _, tool := range []string{"ufw", "firewall-cmd", "nft", "iptables"} {
		if e.has(tool) {
			resp.Installed = append(resp.Installed, tool)
		}
	}
	reads := map[string]*firewallRead{}
	if e.has("ufw") {
		reads[backendUFW] = readUFW(ctx, e)
	}
	if e.has("firewall-cmd") {
		reads[backendFirewalld] = readFirewalld(ctx, e)
	}
	if e.has("iptables") {
		reads[backendIptables] = readIptables(ctx, e)
	}
	if e.has("nft") {
		reads[backendNftables] = readNft(ctx, e)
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
		resp.Active, resp.DefaultIncoming, resp.DefaultOutgoing = r.active, r.in, r.out
		resp.Rules, resp.Raw = r.rules, r.raw
		resp.Warnings = append(resp.Warnings, r.other...)
	} else if len(resp.Installed) == 0 {
		resp.Warnings = append(resp.Warnings, "No firewall tool is installed (ufw, firewalld, nftables or iptables), so every port this node listens on is reachable from its network.")
	} else {
		resp.Warnings = append(resp.Warnings, "A firewall tool is installed but nothing is filtering traffic, so every port this node listens on is reachable from its network.")
	}
	for name, r := range reads {
		if r.cmdFailed != "" && name == chosen || r.cmdFailed != "" && chosen == backendNone {
			resp.Warnings = append(resp.Warnings, r.cmdFailed)
		}
	}
	if len(resp.Rules) > maxFirewallRules {
		resp.Rules, resp.Truncated = resp.Rules[:maxFirewallRules], true
	}
	if len(resp.Raw) > maxFirewallRaw {
		resp.Raw, resp.Truncated = resp.Raw[:maxFirewallRaw], true
	}
	resp.Backend = chosen
	if e.has("ss") {
		resp.Listening = readListening(ctx, e)
	} else {
		resp.Warnings = append(resp.Warnings, "ss (iproute2) is not installed, so what the node listens on could not be listed.")
	}
	return resp
}

func fwRun(ctx context.Context, e sysEnv, name string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, firewallCmdWait)
	defer cancel()
	return e.run(cctx, name, args...)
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

var (
	ufwDefault = regexp.MustCompile(`(?i)(\w+)\s+\((incoming|outgoing)\)`)
	ufwRule    = regexp.MustCompile(`^(\S.*?)\s{2,}(ALLOW|DENY|REJECT|LIMIT)(?: (IN|OUT|FWD))?\s+(.*)$`)
)

func readUFW(ctx context.Context, e sysEnv) *firewallRead {
	r := &firewallRead{}
	out, err := fwRun(ctx, e, "ufw", "status", "verbose")
	if err != nil && len(out) == 0 {
		r.cmdFailed = "ufw is installed but did not answer (it needs root): " + err.Error()
		return r
	}
	inRules := false
	for _, l := range lines(out) {
		r.raw = append(r.raw, l)
		switch {
		case strings.HasPrefix(l, "Status:"):
			r.active = strings.Contains(l, "active") && !strings.Contains(l, "inactive")
		case strings.HasPrefix(l, "Default:"):
			for _, m := range ufwDefault.FindAllStringSubmatch(l, -1) {
				if m[2] == "incoming" {
					r.in = policyWord(m[1])
				} else {
					r.out = policyWord(m[1])
				}
			}
		case strings.HasPrefix(l, "--"):
			inRules = true
		case inRules:
			if m := ufwRule.FindStringSubmatch(l); m != nil {
				rule := &pb.FirewallRule{Text: l, Action: strings.ToLower(m[2]), Direction: strings.ToLower(m[3]), Source: anywhereToEmpty(strings.TrimSpace(strings.TrimSuffix(m[4], "(v6)")))}
				rule.Port, rule.Protocol = splitPortProto(strings.TrimSuffix(strings.TrimSpace(m[1]), " (v6)"))
				if rule.Direction == "" {
					rule.Direction = "in"
				}
				r.rules = append(r.rules, rule)
			}
		}
	}
	return r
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

func readFirewalld(ctx context.Context, e sysEnv) *firewallRead {
	r := &firewallRead{}
	out, err := fwRun(ctx, e, "firewall-cmd", "--state")
	if err != nil || !strings.Contains(string(out), "running") {
		return r // not running: nothing is filtering through it
	}
	r.active = true
	list, err := fwRun(ctx, e, "firewall-cmd", "--list-all")
	if err != nil && len(list) == 0 {
		r.cmdFailed = "firewalld is running but its rules could not be read: " + err.Error()
		return r
	}
	for _, l := range lines(list) {
		r.raw = append(r.raw, l)
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "rule ") { // the rich rules are listed one to a line under "rich rules:"
			r.rules = append(r.rules, &pb.FirewallRule{Text: t, Action: richAction(t), Direction: "in"})
			continue
		}
		key, val, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "target":
			// "default" means reject for incoming traffic that no rule allows.
			if p := policyWord(val); p != "" {
				r.in = p
			} else if val == "default" || val == "%%REJECT%%" {
				r.in = "deny"
			}
		case "services":
			for _, s := range strings.Fields(val) {
				r.rules = append(r.rules, &pb.FirewallRule{Text: "service " + s, Action: "allow", Port: s, Direction: "in"})
			}
		case "ports":
			for _, p := range strings.Fields(val) {
				port, proto := splitPortProto(p)
				r.rules = append(r.rules, &pb.FirewallRule{Text: "port " + p, Action: "allow", Port: port, Protocol: proto, Direction: "in"})
			}
		}
	}
	return r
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

var (
	iptPolicy = regexp.MustCompile(`^-P (\w+) (\w+)`)
	iptRule   = regexp.MustCompile(`^-A (\S+) (.*)$`)
	iptProto  = regexp.MustCompile(`-p (\w+)`)
	iptDport  = regexp.MustCompile(`--dports? (\S+)`)
	iptSrc    = regexp.MustCompile(`-s (\S+)`)
	iptJump   = regexp.MustCompile(`-j (\S+)`)
)

func isSystemChain(name string) bool {
	for _, p := range strings.Fields(systemChainPrefix) {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func readIptables(ctx context.Context, e sysEnv) *firewallRead {
	r := &firewallRead{}
	out, err := fwRun(ctx, e, "iptables", "-S")
	if err != nil && len(out) == 0 {
		r.cmdFailed = "iptables is installed but did not answer (it needs root): " + err.Error()
		return r
	}
	for _, l := range lines(out) {
		r.raw = append(r.raw, l)
		if m := iptPolicy.FindStringSubmatch(l); m != nil {
			switch m[1] {
			case "INPUT":
				r.in = policyWord(m[2])
				r.active = r.active || r.in == "deny"
			case "OUTPUT":
				r.out = policyWord(m[2])
			}
			continue
		}
		m := iptRule.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if isSystemChain(m[1]) || strings.Contains(m[2], "-j KUBE-") || strings.Contains(m[2], "-j DOCKER") {
			r.hasSysRule = true
			continue
		}
		if m[1] != "INPUT" {
			continue
		}
		rule := &pb.FirewallRule{Text: l, Direction: "in", Action: "other"}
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
		r.active = r.active || rule.Action == "deny" || rule.Action == "reject"
	}
	if r.hasSysRule {
		r.other = append(r.other, "Docker, Kubernetes or a network plug-in has added firewall rules of its own; they are not listed here as yours.")
	}
	return r
}

var (
	nftPolicy = regexp.MustCompile(`hook input priority [^;]+; policy (accept|drop)`)
	nftRule   = regexp.MustCompile(`^\s*(?:ip6? saddr (\S+) )?(tcp|udp) dport (\{[^}]*\}|\d+(?:-\d+)?).*?\b(accept|drop|reject)\b`)
	nftTable  = regexp.MustCompile(`^table (\w+) (\S+)`)
	nftChain  = regexp.MustCompile(`^\s+chain (\S+)`)
)

func readNft(ctx context.Context, e sysEnv) *firewallRead {
	r := &firewallRead{}
	out, err := fwRun(ctx, e, "nft", "list", "ruleset")
	if err != nil && len(out) == 0 {
		r.cmdFailed = "nft is installed but did not answer (it needs root): " + err.Error()
		return r
	}
	chain := ""
	inInput := false
	for _, l := range lines(out) {
		r.raw = append(r.raw, l)
		if m := nftChain.FindStringSubmatch(l); m != nil {
			chain, inInput = m[1], false
		}
		if m := nftPolicy.FindStringSubmatch(l); m != nil {
			inInput = true
			if p := policyWord(m[1]); p != "" && r.in != "deny" {
				r.in = p
			}
			r.active = r.active || m[1] == "drop"
		}
		if isSystemChain(chain) {
			r.hasSysRule = true
			continue
		}
		if m := nftRule.FindStringSubmatch(l); m != nil && inInput {
			act := map[string]string{"accept": "allow", "drop": "deny", "reject": "reject"}[m[4]]
			r.rules = append(r.rules, &pb.FirewallRule{Text: strings.TrimSpace(l), Action: act, Protocol: m[2], Port: strings.Trim(strings.ReplaceAll(m[3], " ", ""), "{}"), Source: m[1], Direction: "in"})
			r.active = r.active || act != "allow"
		}
	}
	if r.hasSysRule {
		r.other = append(r.other, "Docker, Kubernetes or a network plug-in has added firewall rules of its own; they are not listed here as yours.")
	}
	return r
}

// readListening lists what accepts connections: "ss -H -tulnp".
func readListening(ctx context.Context, e sysEnv) []*pb.ListeningPort {
	out, err := fwRun(ctx, e, "ss", "-H", "-tulnp")
	if err != nil && len(out) == 0 {
		return nil
	}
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
	port, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return s, 0
	}
	return strings.Trim(s[:i], "[]"), port
}

// GetFirewall reads the node's firewall and what is listening. It changes nothing.
func (s *AgentService) GetFirewall(ctx context.Context, _ *pb.GetFirewallRequest) (*pb.GetFirewallResponse, error) {
	return collectFirewall(ctx, realSysEnv()), nil
}
