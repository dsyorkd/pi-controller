package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const changeKindFirewall = "firewall"

// firewallChange allows or denies a port, removes such a rule, or turns ufw on
// or off, through the tool that already controls the node. It never installs
// or switches a tool. Everything it does is checked by the lockout guard
// (sysfirewallguard.go) and undone by the change engine if it is not confirmed
// from a new connection.
type firewallChange struct{}

type fwWanted struct {
	action, backend, proto, source string
	ports                          portRange
	allowNetboot                   bool
	ufwAdded                       []ufwEntry // the rules ufw holds, whether it is on or not
	ufwTotal                       int        // every rule it holds, including those that are not port rules
}

var fwActions = map[string]bool{"allow": true, "deny": true, "remove": true, "enable": true, "disable": true}

func cleanFirewall(c *pb.SystemChange) (fwWanted, error) {
	w := fwWanted{action: strings.TrimSpace(c.GetFirewallAction()), backend: strings.TrimSpace(c.GetFirewallBackend()),
		proto: strings.ToLower(strings.TrimSpace(c.GetFirewallProtocol())), source: strings.TrimSpace(c.GetFirewallSource()), allowNetboot: c.GetAllowNetboot()}
	if !fwActions[w.action] {
		return w, status.Errorf(codes.InvalidArgument, "the firewall action must be allow, deny, remove, enable or disable")
	}
	switch w.backend {
	case backendUFW, backendFirewalld, backendNftables:
	default:
		return w, status.Errorf(codes.InvalidArgument, "the firewall tool must be ufw, firewalld or nftables")
	}
	if w.action == "enable" || w.action == "disable" {
		if w.backend != backendUFW {
			return w, status.Errorf(codes.InvalidArgument, "only ufw can be turned on or off from here")
		}
		return w, nil
	}
	if w.proto != "tcp" && w.proto != "udp" {
		return w, status.Errorf(codes.InvalidArgument, "the protocol must be tcp or udp")
	}
	r, err := parsePortRange(c.GetFirewallPort())
	if err != nil {
		return w, status.Error(codes.InvalidArgument, err.Error())
	}
	w.ports = r
	if w.source != "" {
		if p, err := netip.ParsePrefix(w.source); err == nil {
			w.source = p.Masked().String()
		} else if a, err := netip.ParseAddr(w.source); err == nil {
			w.source = a.String()
		} else {
			return w, status.Errorf(codes.InvalidArgument, "the source must be an address or a network such as 192.168.4.0/24")
		}
	}
	return w, nil
}

func (w fwWanted) v6Source() bool { return strings.Contains(w.source, ":") }

// fwCmd is one command and the command that undoes it.
type fwCmd struct {
	label string
	do    []string
	undo  []string
}

// fwStash keeps what apply saw for verify, which gets no record. Only one
// change runs at a time.
var fwStash struct {
	sync.Mutex
	before *pb.GetFirewallResponse
	keep   keepSet
	tag    string
}

func (firewallChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanFirewall(c)
	if err != nil {
		return nil, err
	}
	p, _, _, _ := planFirewall(ctx, e, w, "pi-agent:plan")
	return p, nil
}

// planFirewall works out what a change would do and whether it is allowed. It
// returns the commands, what the node looks like now and the kept-open list.
func planFirewall(ctx context.Context, e sysEnv, w fwWanted, tag string) (*pb.SystemChangePlan, []fwCmd, *pb.GetFirewallResponse, keepSet) {
	p := &pb.SystemChangePlan{Summary: fwSummary(w)}
	refuse := func(format string, a ...any) (*pb.SystemChangePlan, []fwCmd, *pb.GetFirewallResponse, keepSet) {
		p.Refused = fmt.Sprintf(format, a...)
		return p, nil, nil, keepSet{}
	}
	fw := collectFirewall(ctx, e)
	p.Before = fmt.Sprintf("%s controls the firewall (%s)", fw.Backend, fw.Verdict)
	if w.action == "enable" && w.backend == backendUFW && fw.Backend == backendNone && e.has("ufw") {
		p.Before = "ufw is installed and off; nothing filters incoming traffic"
	} else if fw.Backend != w.backend {
		if w.action == "enable" && fw.Backend != backendNone {
			return refuse("%s is already filtering this node's traffic; two firewall tools overwrite each other, so ufw is not turned on beside it", fw.Backend)
		}
		return refuse("%s controls this node's firewall, not %s; a tool is never installed or switched from here, and the page may be out of date", fw.Backend, w.backend)
	}
	if w.backend == backendUFW && !e.has("ufw") || w.backend == backendFirewalld && !e.has("firewall-cmd") || w.backend == backendNftables && !e.has("nft") {
		return refuse("%s is not installed", w.backend)
	}
	// What cannot be read cannot be shown safe.
	for _, f := range fw.Families {
		if f.State == stUnknown && w.action != "disable" {
			return refuse("the %s rules could not be read completely (%s), so the change cannot be shown safe", f.Family, f.Detail)
		}
	}
	k := buildKeepSet(ctx, e)
	if k.why != "" {
		return refuse("%s", k.why)
	}
	p.KeptOpen = k.lines()
	if k.netboot {
		if !w.allowNetboot {
			return refuse("%s", netbootRefusedReason)
		}
		if fw.DefaultOutgoing == "deny" {
			return refuse("this node boots from the network and its firewall blocks outgoing traffic by default, which can cut it off from its boot server")
		}
		p.Warnings = append(p.Warnings, "this node boots from the network: replies to what it started stay allowed, and its boot traffic is not touched")
	}
	if w.backend == backendUFW {
		out, err := fwRun(ctx, e, "ufw", "show", "added")
		if err != nil {
			return refuse("ufw's rules could not be listed (%v), so where a rule goes cannot be worked out", firstLine(err.Error(), nil))
		}
		w.ufwAdded, w.ufwTotal = parseUFWAdded(out)
	}
	cmds, err := fwCommands(ctx, e, w, fw, k, tag)
	if err != nil {
		return refuse("%s", err.Error())
	}
	for _, cmd := range cmds {
		p.Steps = append(p.Steps, strings.Join(cmd.do, " "))
	}
	// Deny rules and removals: what they touch.
	switch w.action {
	case "deny":
		if hit := k.touching(w.proto, w.ports); len(hit) > 0 {
			return refuse("%s/%s is needed to reach or run this node (%s), so a rule that blocks it is not made from here", w.ports, w.proto, hit[0].why)
		}
		p.After = fmt.Sprintf("%s/%s is blocked%s", w.ports, w.proto, fromSource(w))
	case "allow":
		p.After = fmt.Sprintf("%s/%s is allowed%s", w.ports, w.proto, fromSource(w))
		if w.source == "" {
			p.Warnings = append(p.Warnings, "anyone who can reach this node will be able to connect to this port")
		}
	case "remove":
		p.After = fmt.Sprintf("the rule for %s/%s%s is gone", w.ports, w.proto, fromSource(w))
	case "enable":
		p.After = "ufw filters incoming traffic; what the node needs stays allowed"
		if why := ufwEnableChecks(ctx, e, fw); why != "" {
			return refuse("%s", why)
		}
	case "disable":
		p.After = "ufw is off: every port this node listens on is reachable from its network"
		p.Warnings = append(p.Warnings, "turning the firewall off exposes every port this node listens on")
	}
	// The rules the node would have afterwards, not only the one being added.
	if w.backend != backendNftables || w.action == "remove" {
		after := simulateFirewall(e, fw, w, k)
		v6 := ipv6Matters(ctx)
		var bad []string
		for _, l := range lockouts(k, fw, after) {
			if strings.HasPrefix(l, "IPv6") && !v6 {
				continue // nothing reaches this node over IPv6 now
			}
			bad = append(bad, l)
		}
		if len(bad) > 0 {
			return refuse("this would cut off what keeps the node working: %s", strings.Join(bad, "; "))
		}
	}
	if w.backend == backendNftables {
		p.Warnings = append(p.Warnings, "nftables rules made here are not saved: they are gone after a restart unless they are also in the nftables configuration")
	}
	return p, cmds, fw, k
}

func fromSource(w fwWanted) string {
	if w.source == "" {
		return ""
	}
	return " from " + w.source
}

func fwSummary(w fwWanted) string {
	switch w.action {
	case "enable":
		return "Turn ufw on"
	case "disable":
		return "Turn ufw off"
	}
	verb := map[string]string{"allow": "Allow", "deny": "Block", "remove": "Remove the rule for"}[w.action]
	return fmt.Sprintf("%s %s/%s%s (%s)", verb, w.ports, w.proto, fromSource(w), w.backend)
}

// ipv6Matters says whether this node is reached over IPv6 right now.
func ipv6Matters(ctx context.Context) bool {
	a := peerAddress(ctx)
	if a == "" {
		return false
	}
	h, _ := splitHostPort(a)
	ip, err := netip.ParseAddr(strings.SplitN(h, "%", 2)[0])
	return err == nil && ip.Is6() && !ip.Is4In6()
}

var (
	ufwDefaultInput = regexp.MustCompile(`(?m)^\s*DEFAULT_INPUT_POLICY\s*=\s*"?(\w+)"?`)
	ufwV6Setting    = regexp.MustCompile(`(?m)^\s*IPV6\s*=\s*"?(yes|no)"?`)
)

// ufwEnableChecks looks at what ufw puts in front of the user's rules:
// replies to existing connections, DHCP and the ICMPv6 that IPv6 needs. If a
// person removed them, turning ufw on would break the node without any deny
// rule.
func ufwEnableChecks(ctx context.Context, e sysEnv, fw *pb.GetFirewallResponse) string {
	if fw.Active {
		return "ufw is already on"
	}
	read := func(p string) (string, bool) {
		b, err := os.ReadFile(e.fs.path(p))
		return string(b), err == nil
	}
	v4, ok4 := read("/etc/ufw/before.rules")
	v6, ok6 := read("/etc/ufw/before6.rules")
	if !ok4 || !ok6 {
		return "ufw's before.rules and before6.rules could not be read, so what ufw lets through first cannot be checked"
	}
	if !strings.Contains(v4, "ESTABLISHED") || !strings.Contains(v6, "ESTABLISHED") {
		return "/etc/ufw/before.rules or before6.rules no longer accept replies to existing connections; turning ufw on would break the node"
	}
	if !strings.Contains(v4, "dport 68") {
		return "/etc/ufw/before.rules no longer allows DHCP replies; turning ufw on could lose the node's address"
	}
	if !strings.Contains(v6, "neighbor-solicitation") || !strings.Contains(v6, "router-advertisement") {
		return "/etc/ufw/before6.rules no longer allows the ICMPv6 that IPv6 needs (neighbour discovery and router advertisements)"
	}
	if b, ok := read("/etc/default/ufw"); ok {
		if m := ufwV6Setting.FindStringSubmatch(b); m != nil && m[1] == "no" && ipv6Matters(ctx) {
			return "this node is reached over IPv6 now, and ufw with IPV6=no drops all IPv6 traffic"
		}
	}
	return ""
}

// simulateFirewall is the view of the node after the change, built from the
// view now: the rules ufw and firewalld would list.
func simulateFirewall(e sysEnv, fw *pb.GetFirewallResponse, w fwWanted, k keepSet) *pb.GetFirewallResponse {
	after := proto.Clone(fw).(*pb.GetFirewallResponse)
	rule := func(action string) *pb.FirewallRule {
		return &pb.FirewallRule{Action: action, Port: w.ports.String(), Protocol: w.proto, Source: w.source, Direction: "in", Family: ruleFamily(w)}
	}
	matches := func(r *pb.FirewallRule) bool {
		return r.Port == w.ports.String() && r.Protocol == w.proto && r.Source == w.source && (w.source == "" || r.Family == ruleFamily(w))
	}
	switch w.action {
	case "deny":
		after.Rules = append([]*pb.FirewallRule{rule("deny")}, after.Rules...) // inserted at the top
	case "allow":
		after.Rules = append(after.Rules, rule("allow"))
	case "remove":
		var keep []*pb.FirewallRule
		for _, r := range after.Rules {
			// nftables: only a rule made here is removed, so only that one stops counting.
			own := w.backend != backendNftables || strings.Contains(r.Text, `comment "pi-agent:`)
			if !(own && matches(r) && (r.Action == "allow" || r.Action == "deny")) {
				keep = append(keep, r)
			}
		}
		after.Rules = keep
	case "enable":
		after.Active = true
		in := "deny"
		if b, err := os.ReadFile(e.fs.path("/etc/default/ufw")); err == nil {
			if m := ufwDefaultInput.FindStringSubmatch(string(b)); m != nil && strings.ToUpper(m[1]) == "ACCEPT" {
				in = "allow"
			}
			if m := ufwV6Setting.FindStringSubmatch(string(b)); m != nil && m[1] == "no" {
				after.Families = []*pb.FirewallFamily{{Family: famV4}, {Family: famV6}}
				after.Families[0].State, after.Families[1].State = ternary(in == "deny", stProtected, stOpen), stProtected // ufw drops IPv6 when it is off
			}
		}
		if len(after.Families) == 0 {
			st := ternary(in == "deny", stProtected, stOpen)
			after.Families = []*pb.FirewallFamily{{Family: famV4, State: st}, {Family: famV6, State: st}}
		}
		var top []*pb.FirewallRule
		for _, en := range k.entries { // the allows enable adds first
			top = append(top, &pb.FirewallRule{Action: "allow", Port: en.ports.String(), Protocol: en.proto, Direction: "in"})
		}
		after.Rules = append(top, after.Rules...)
	case "disable":
		after.Active = false
	}
	return after
}

func ruleFamily(w fwWanted) string {
	switch {
	case w.source == "":
		return "both"
	case w.v6Source():
		return famV6
	}
	return famV4
}

// ---- the commands, for each tool ----

func fwCommands(ctx context.Context, e sysEnv, w fwWanted, fw *pb.GetFirewallResponse, k keepSet, tag string) ([]fwCmd, error) {
	switch w.backend {
	case backendUFW:
		return ufwCommands(w, fw, k)
	case backendFirewalld:
		return firewalldCommands(ctx, e, w, fw)
	}
	return nftCommands(ctx, e, w, tag)
}

func (w fwWanted) ufwSpec(ports string) []string {
	if w.source == "" {
		return []string{ports + "/" + w.proto}
	}
	return []string{"proto", w.proto, "from", w.source, "to", "any", "port", ports}
}

// ufwEntry is a rule as "ufw show added" lists it.
type ufwEntry struct{ action, port, proto, src string }

var (
	// A rule may carry a comment ("ufw allow 80/tcp comment 'web'"); it is still the rule.
	ufwAddedPlain = regexp.MustCompile(`^ufw (allow|deny|reject|limit)(?: in)? (\d+(?::\d+)?)/(tcp|udp)(?: comment .*)?$`)
	ufwAddedFrom  = regexp.MustCompile(`^ufw (allow|deny|reject|limit)(?: in)? from (\S+) to any port (\d+(?::\d+)?) proto (tcp|udp)(?: comment .*)?$`)
)

func parseUFWAdded(out []byte) (rules []ufwEntry, total int) {
	for _, l := range lines(out) {
		if !strings.HasPrefix(l, "ufw ") {
			continue
		}
		total++
		if m := ufwAddedPlain.FindStringSubmatch(l); m != nil {
			rules = append(rules, ufwEntry{m[1], m[2], m[3], ""})
		} else if m := ufwAddedFrom.FindStringSubmatch(l); m != nil {
			rules = append(rules, ufwEntry{m[1], m[3], m[4], strings.TrimSuffix(m[2], "/32")})
		}
	}
	return rules, total
}

func (w fwWanted) sameRule(r ufwEntry) bool {
	return r.port == w.ports.String() && r.proto == w.proto && r.src == w.source
}

// ufwFirst is the start of a command that puts a rule in front of the others. ufw
// has no position 1 while it has no rules, and the first rule is then the front.
func ufwFirst(verdict string, remaining int) []string {
	if remaining <= 0 {
		return []string{"ufw", verdict}
	}
	return []string{"ufw", "insert", "1", verdict}
}

func (w fwWanted) ufwSpecFor(r ufwEntry) []string {
	return fwWanted{proto: r.proto, source: r.src}.ufwSpec(r.port)
}

// ufwPut makes a rule, replacing one for the same traffic that says the
// opposite: ufw treats them as one rule and flips it in place, which would
// leave a deny behind an earlier allow, so the old one is deleted and the new
// one goes where it must. front puts it ahead of the others (a deny must be).
func (w fwWanted) ufwPut(verdict string, r ufwEntry, existing []ufwEntry, total int, front bool) []fwCmd {
	spec := w.ufwSpecFor(r)
	var cmds []fwCmd
	remaining := total
	for _, old := range existing {
		if old.port == r.port && old.proto == r.proto && old.src == r.src {
			if old.action == verdict {
				return nil // already there: nothing to do and nothing to undo
			}
			cmds = append(cmds, fwCmd{"replace the " + old.action + " rule", cat([]string{"ufw", "--force", "delete", old.action}, spec),
				cat(ufwFirst(old.action, remaining), spec)})
			remaining--
		}
	}
	add := cat([]string{"ufw", verdict}, spec)
	if front {
		add = cat(ufwFirst(verdict, remaining), spec)
	}
	return append(cmds, fwCmd{verdict, add, cat([]string{"ufw", "--force", "delete", verdict}, spec)})
}

func ufwCommands(w fwWanted, fw *pb.GetFirewallResponse, k keepSet) ([]fwCmd, error) {
	r := ufwEntry{"", w.ports.String(), w.proto, w.source}
	switch w.action {
	case "allow", "deny":
		cmds := w.ufwPut(w.action, r, w.ufwAdded, w.ufwTotal, w.action == "deny")
		if cmds == nil {
			return nil, fmt.Errorf("that rule is already there")
		}
		return cmds, nil
	case "remove":
		for _, old := range w.ufwAdded {
			if w.sameRule(old) && (old.action == "allow" || old.action == "deny") {
				spec := w.ufwSpecFor(old)
				return []fwCmd{{"remove", cat([]string{"ufw", "--force", "delete", old.action}, spec), cat(ufwFirst(old.action, w.ufwTotal-1), spec)}}, nil
			}
		}
		return nil, fmt.Errorf("no allow or deny rule for %s/%s%s was found", w.ports, w.proto, fromSource(w))
	case "disable":
		return []fwCmd{{"disable", []string{"ufw", "--force", "disable"}, []string{"ufw", "--force", "enable"}}}, nil
	case "enable":
		var cmds []fwCmd
		total := w.ufwTotal
		// Everything the node needs is allowed first, at the top, so turning ufw on cannot lock it out.
		for _, en := range k.entries {
			need := ufwEntry{"allow", en.ports.String(), en.proto, ""}
			put := w.ufwPut("allow", need, w.ufwAdded, total, true)
			cmds = append(cmds, put...)
			if len(put) > 0 {
				total++
			}
		}
		for _, i := range k.ifaces {
			if strings.Contains(strings.Join(fw.Raw, "\n"), " on "+i) {
				continue
			}
			cmds = append(cmds, fwCmd{"keep " + i, append(ufwFirst("allow", total), "in", "on", i), []string{"ufw", "--force", "delete", "allow", "in", "on", i}})
			total++
		}
		cmds = append(cmds, fwCmd{"enable", []string{"ufw", "--force", "enable"}, []string{"ufw", "--force", "disable"}})
		return cmds, nil
	}
	return nil, fmt.Errorf("unknown action")
}

func firewalldCommands(ctx context.Context, e sysEnv, w fwWanted, fw *pb.GetFirewallResponse) ([]fwCmd, error) {
	zb, err := fwRun(ctx, e, "firewall-cmd", "--get-default-zone")
	zone := strings.TrimSpace(string(zb))
	if err != nil || zone == "" {
		return nil, fmt.Errorf("the default zone of firewalld could not be read")
	}
	port := strings.ReplaceAll(w.ports.String(), ":", "-")
	famAttr := ""
	if w.source != "" {
		famAttr = `family="ipv4" `
		if w.v6Source() {
			famAttr = `family="ipv6" `
		}
	}
	src := ""
	if w.source != "" {
		src = `source address="` + w.source + `" `
	}
	rich := func(verdict string) string {
		return fmt.Sprintf(`rule %s%sport port="%s" protocol="%s" %s`, famAttr, src, port, w.proto, verdict)
	}
	// has asks firewalld whether one side (running or saved) already holds a rule. Exit 0 is yes, and
	// exit 1 with "no" is no; anything else is not an answer.
	has := func(permanent, isRich bool, spec string) (bool, error) {
		args := []string{"--zone=" + zone}
		if permanent {
			args = append([]string{"--permanent"}, args...)
		}
		args = append(args, map[bool]string{true: "--query-rich-rule=", false: "--query-port="}[isRich]+spec)
		out, err := fwRun(ctx, e, "firewall-cmd", args...)
		var ee *exec.ExitError
		switch {
		case err == nil:
			return true, nil
		case errors.As(err, &ee) && ee.ExitCode() == 1 && strings.TrimSpace(string(out)) == "no":
			return false, nil
		}
		return false, fmt.Errorf("firewalld did not say whether the rule exists (%v)", err)
	}
	// pair is the runtime change and the saved one, each only where it changes something. A rule that is
	// already in one side is left alone there and is not undone: undoing it would remove what was there before.
	pair := func(label, spec string, isRich, adding bool) ([]fwCmd, error) {
		z := "--zone=" + zone
		flag := func(verb string) string {
			return map[bool]string{true: "--" + verb + "-rich-rule=", false: "--" + verb + "-port="}[isRich]
		}
		do, undo := flag("add"), flag("remove")
		if !adding {
			do, undo = undo, do
		}
		var cmds []fwCmd
		for _, permanent := range []bool{false, true} {
			present, err := has(permanent, isRich, spec)
			if err != nil {
				return nil, err
			}
			if present == adding {
				continue // already as wanted on this side
			}
			pre := []string{"firewall-cmd"}
			name := label
			if permanent {
				pre = append(pre, "--permanent")
				name += " (kept after a reload)"
			}
			cmds = append(cmds, fwCmd{name, append(append([]string{}, pre...), z, do+spec), append(append([]string{}, pre...), z, undo+spec)})
		}
		if len(cmds) == 0 {
			if adding {
				return nil, fmt.Errorf("that rule is already there")
			}
			return nil, fmt.Errorf("that rule is already gone")
		}
		return cmds, nil
	}
	switch w.action {
	case "allow":
		if w.source == "" {
			return pair("allow", port+"/"+w.proto, false, true)
		}
		return pair("allow", rich("accept"), true, true)
	case "deny":
		return pair("deny", rich("drop"), true, true)
	case "remove":
		for _, r := range fw.Rules {
			if r.Zone != zone || r.Action != "allow" && r.Action != "deny" {
				continue
			}
			if strings.HasPrefix(r.Text, "port ") && w.source == "" && r.Port == w.ports.String() && r.Protocol == w.proto {
				return pair("remove", port+"/"+w.proto, false, false)
			}
			if strings.HasPrefix(r.Text, "rule ") && r.Port == w.ports.String() && r.Protocol == w.proto && r.Source == w.source {
				return pair("remove", r.Text, true, false)
			}
			if strings.HasPrefix(r.Text, "service ") && r.Port == w.ports.String() && r.Protocol == w.proto {
				return nil, fmt.Errorf("%s/%s is opened by the firewalld %s, which belongs to firewalld itself", w.ports, w.proto, r.Text)
			}
		}
		return nil, fmt.Errorf("no rule for %s/%s%s was found in the zone %s", w.ports, w.proto, fromSource(w), zone)
	}
	return nil, fmt.Errorf("firewalld cannot be turned on or off from here")
}

var nftHandle = regexp.MustCompile(`\s*# handle (\d+)\s*$`)

func nftCommands(ctx context.Context, e sysEnv, w fwWanted, tag string) ([]fwCmd, error) {
	out, err := fwRun(ctx, e, "nft", "-a", "list", "ruleset")
	if err != nil {
		return nil, fmt.Errorf("nft could not be read: %v", err)
	}
	chains, _ := parseNft(out)
	var targets []*nftChain
	for _, c := range chains {
		if c.hook == "input" && (c.family == "ip" || c.family == "ip6" || c.family == "inet") && !isSystemTable(c.table) && !isSystemChain(c.name) && c.table != "pi_agent" && c.policy == "drop" {
			targets = append(targets, c)
		}
	}
	var own *nftChain
	for _, c := range chains {
		if c.table == "pi_agent" && c.name == "input" {
			own = c
		}
	}
	port := strings.ReplaceAll(w.ports.String(), ":", "-")
	expr := func(verdict, t string) []string {
		var x []string
		if w.source != "" {
			x = append(x, ternary(w.v6Source(), "ip6", "ip"), "saddr", w.source)
		}
		return append(x, w.proto, "dport", port, verdict, "comment", `"`+t+`"`)
	}
	deleteTagged := func(fam, table, chain string) []string {
		script := fmt.Sprintf(`nft -a list chain %s %s %s 2>/dev/null | sed -n 's/.*comment "%s".*# handle \([0-9][0-9]*\)$/\1/p' | while read h; do nft delete rule %s %s %s handle "$h"; done; true`,
			fam, table, chain, regexp.QuoteMeta(tag), fam, table, chain)
		return []string{"sh", "-c", script}
	}
	switch w.action {
	case "allow", "deny":
		verdict := ternary(w.action == "allow", "accept", "drop")
		if len(targets) > 2 {
			return nil, fmt.Errorf("several tables drop incoming traffic by default (%d chains), so it cannot be told where the rule belongs", len(targets))
		}
		if len(targets) == 0 {
			if w.action == "allow" {
				return nil, fmt.Errorf("nothing in nftables blocks incoming traffic by default, so there is nothing to allow")
			}
			var cmds []fwCmd
			if own == nil {
				cmds = append(cmds,
					fwCmd{"create the table", []string{"nft", "add", "table", "inet", "pi_agent"}, []string{"true"}},
					fwCmd{"create the chain", []string{"nft", "add", "chain", "inet", "pi_agent", "input", "{ type filter hook input priority -10 ; policy accept ; }"},
						[]string{"sh", "-c", `if ! nft list chain inet pi_agent input 2>/dev/null | grep -q comment; then nft delete table inet pi_agent 2>/dev/null; fi; true`}})
			}
			return append(cmds, fwCmd{"block", append([]string{"nft", "insert", "rule", "inet", "pi_agent", "input"}, expr(verdict, tag)...), deleteTagged("inet", "pi_agent", "input")}), nil
		}
		var cmds []fwCmd
		for _, c := range targets {
			if w.v6Source() && c.family == "ip" || w.source != "" && !w.v6Source() && c.family == "ip6" {
				continue
			}
			cmds = append(cmds, fwCmd{w.action + " in " + c.family + " " + c.table + " " + c.name, append([]string{"nft", "insert", "rule", c.family, c.table, c.name}, expr(verdict, tag)...), deleteTagged(c.family, c.table, c.name)})
		}
		if len(cmds) == 0 {
			return nil, fmt.Errorf("no chain that drops by default takes a rule for that source address")
		}
		return cmds, nil
	case "remove":
		// The undo of a removal puts the rule back at the top of its chain, not where it was. Rules made here
		// are allows and blocks for one port each, so their order among each other does not matter.
		var cmds []fwCmd
		for _, c := range chains {
			if c.hook != "input" {
				continue
			}
			for _, l := range c.rules {
				m := nftHandle.FindStringSubmatch(l)
				if m == nil || !strings.Contains(l, `comment "pi-agent:`) || !strings.Contains(l, "dport "+port+" ") {
					continue
				}
				if w.source == "" && strings.Contains(l, "saddr") || w.source != "" && !strings.Contains(l, "saddr "+w.source+" ") {
					continue
				}
				text := nftHandle.ReplaceAllString(l, "")
				cmds = append(cmds, fwCmd{"remove", []string{"nft", "delete", "rule", c.family, c.table, c.name, "handle", m[1]}, append([]string{"nft", "insert", "rule", c.family, c.table, c.name}, strings.Fields(text)...)})
			}
		}
		if len(cmds) == 0 {
			return nil, fmt.Errorf("no rule made from here for %s/%s%s was found; a rule that was not made from here is removed with nft itself", w.ports, w.proto, fromSource(w))
		}
		return cmds, nil
	}
	return nil, fmt.Errorf("nftables cannot be turned on or off from here")
}

func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func (firewallChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanFirewall(c)
	if err != nil {
		return err
	}
	tag := "pi-agent:" + s.rec.ID
	p, cmds, fw, k := planFirewall(ctx, e, w, tag)
	if p.Refused != "" {
		return fmt.Errorf("%s", p.Refused)
	}
	fwStash.Lock()
	fwStash.before, fwStash.keep, fwStash.tag = fw, k, tag
	fwStash.Unlock()
	return runFirewallCmds(ctx, s, w, cmds)
}

// runFirewallCmds runs the commands of a firewall change with every undo on disk first. The undo of the later
// steps runs first. Another kind of change that has to open a port (SSH) uses it too.
func runFirewallCmds(ctx context.Context, s *stepper, w fwWanted, cmds []fwCmd) error {
	if w.backend == backendUFW {
		// ufw keeps its rules in files: they are saved whole and put back whole, so the rules come back
		// in the order they had and the on or off state is what it was, whatever rules were made by hand.
		s.record(ufwReloadCmd())
		for _, f := range ufwStateFiles {
			s.snapshot(f)
		}
	} else {
		for _, cmd := range cmds {
			s.record(cmd.undo)
		}
	}
	for _, cmd := range cmds {
		out, err := s.e.run(ctx, cmd.do[0], cmd.do[1:]...)
		if err != nil {
			return fmt.Errorf("%s: %w %s", strings.Join(cmd.do, " "), err, firstLine(string(out), nil))
		}
	}
	if w.backend == backendUFW {
		s.markWritten(ufwStateFiles...)
	}
	return nil
}

// ufwStateFiles are where ufw keeps its rules and whether it is on.
var ufwStateFiles = []string{"/etc/ufw/user.rules", "/etc/ufw/user6.rules", "/etc/ufw/ufw.conf"}

// ufwReloadCmd makes ufw load what the restored files say, on or off. It is safe to run any number of times.
func ufwReloadCmd() []string {
	return []string{"sh", "-c", `if grep -qi '^ENABLED=yes' /etc/ufw/ufw.conf 2>/dev/null; then ufw --force reload || ufw --force enable; else ufw --force disable; fi`}
}

func (firewallChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanFirewall(c)
	if err != nil {
		return err
	}
	fwStash.Lock()
	before, k, tag := fwStash.before, fwStash.keep, fwStash.tag
	fwStash.Unlock()
	if before == nil {
		return fmt.Errorf("what the firewall looked like before was not kept, so the result cannot be checked")
	}
	after := collectFirewall(ctx, e)
	if after.Backend != w.backend && w.action != "disable" {
		return fmt.Errorf("%s no longer controls the firewall", w.backend)
	}
	for _, f := range after.Families {
		if f.State == stUnknown {
			return fmt.Errorf("the %s rules could not be read afterwards", f.Family)
		}
	}
	has := func(action string) bool {
		for _, r := range after.Rules {
			if r.Port == w.ports.String() && r.Protocol == w.proto && r.Source == w.source && (action == "" || r.Action == action) {
				return true
			}
		}
		return false
	}
	switch w.action {
	case "allow", "deny":
		if w.backend == backendNftables {
			out, err := fwRun(ctx, e, "nft", "list", "ruleset")
			if err != nil || !strings.Contains(string(out), tag) {
				return fmt.Errorf("the new nftables rule is not in the ruleset")
			}
		} else if !has(w.action) && after.Active {
			return fmt.Errorf("the new rule is not in the list afterwards")
		}
	case "remove":
		if w.backend != backendNftables && after.Active && has("") {
			return fmt.Errorf("the rule is still in the list")
		}
	case "enable":
		if !after.Active {
			return fmt.Errorf("ufw is not active")
		}
	case "disable":
		if after.Active && after.Backend == backendUFW {
			return fmt.Errorf("ufw is still active")
		}
	}
	if w.backend != backendNftables {
		v6 := ipv6Matters(ctx)
		for _, l := range lockouts(k, before, after) {
			if strings.HasPrefix(l, "IPv6") && !v6 {
				continue
			}
			return fmt.Errorf("%s", l)
		}
	}
	return nil
}
