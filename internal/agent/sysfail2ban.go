package agent

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	secF2BBan    = "fail2ban_ban"
	secF2BUnban  = "fail2ban_unban"
	maxBannedIPs = 100
)

var reBannedList = regexp.MustCompile(`(?m)Banned IP list:[ \t]*(.*)$`)

// isFail2banAction says whether a security change is about fail2ban.
func isFail2banAction(c *pb.SystemChange) bool {
	a := strings.TrimSpace(c.GetSecurityAction())
	return a == secF2BBan || a == secF2BUnban
}

type f2bWanted struct {
	ban  bool
	jail string
	ip   netip.Addr
}

func cleanFail2ban(c *pb.SystemChange) (f2bWanted, error) {
	w := f2bWanted{ban: strings.TrimSpace(c.GetSecurityAction()) == secF2BBan, jail: strings.TrimSpace(c.GetSecurityJail())}
	if !reJailName.MatchString(w.jail) {
		return w, status.Error(codes.InvalidArgument, "name the jail (letters, digits, dot, dash and underscore)")
	}
	a, err := netip.ParseAddr(strings.TrimSpace(c.GetSecurityIp()))
	if err != nil {
		return w, status.Error(codes.InvalidArgument, "give one IP address (a single address, not a range or a name)")
	}
	a = a.Unmap()
	if a.IsUnspecified() || a.IsMulticast() || a.Zone() != "" {
		return w, status.Error(codes.InvalidArgument, "that is not an address a node can be reached from")
	}
	w.ip = a
	return w, nil
}

// f2bBannedNow reads the addresses a jail has banned, from fail2ban itself.
func f2bBannedNow(ctx context.Context, e sysEnv, jail string) (ips []string, err error) {
	out, err := fwRun(ctx, e, "fail2ban-client", "status", jail)
	if err != nil {
		return nil, fmt.Errorf("fail2ban-client status %s: %w", jail, err)
	}
	if !strings.Contains(string(out), "Banned IP list") {
		return nil, fmt.Errorf("fail2ban-client did not say what is banned in %s", jail)
	}
	if m := reBannedList.FindStringSubmatch(string(out)); m != nil {
		for _, f := range strings.Fields(m[1]) {
			if a, err := netip.ParseAddr(f); err == nil {
				ips = append(ips, a.Unmap().String())
			}
		}
	}
	return ips, nil
}

// f2bOwnAddrs lists the addresses the node itself has.
func f2bOwnAddrs(ctx context.Context, e sysEnv) ([]netip.Addr, error) {
	if !e.has("ip") {
		return nil, fmt.Errorf("the ip tool is not installed, so the node's own addresses cannot be read")
	}
	out, err := e.run(ctx, "ip", "-o", "addr", "show")
	if err != nil {
		return nil, fmt.Errorf("ip addr show: %w", err)
	}
	var addrs []netip.Addr
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		for i, w := range f {
			if (w == "inet" || w == "inet6") && i+1 < len(f) {
				if p, err := netip.ParsePrefix(f[i+1]); err == nil {
					addrs = append(addrs, p.Addr().Unmap())
				}
			}
		}
	}
	return addrs, nil
}

// f2bKeepsOut says why an address may not be banned: it is one the node needs to hear from.
func f2bKeepsOut(ctx context.Context, e sysEnv, ip netip.Addr) string {
	if ip.IsLoopback() {
		return "that is this node's own loopback address"
	}
	if h := peerHost(ctx); h != "" {
		if p, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil && p.Unmap() == ip {
			return "that is the address the controller is calling from, so banning it would cut the controller off"
		}
	}
	own, err := f2bOwnAddrs(ctx, e)
	if err != nil {
		return err.Error() + ", so it is not known whether this is the node's own address"
	}
	for _, a := range own {
		if a == ip {
			return "that is one of this node's own addresses"
		}
	}
	if gw, _ := parseDefaultRoute(e.fs); gw != "" {
		if a, err := netip.ParseAddr(gw); err == nil && a == ip {
			return "that is this node's default gateway"
		}
	}
	for _, d := range parseResolvConf(e.fs) {
		if a, err := netip.ParseAddr(d); err == nil && a.Unmap() == ip {
			return "that is one of this node's DNS servers"
		}
	}
	_, nodeIPs := k3sConfigIfaces(ctx, e)
	for _, n := range nodeIPs {
		if a, err := netip.ParseAddr(strings.TrimSpace(n)); err == nil && a.Unmap() == ip {
			return "that is a K3s node address"
		}
	}
	return ""
}

func f2bProblem(ctx context.Context, e sysEnv, w f2bWanted) (banned bool, why string) {
	f := securityFail2ban(ctx, e)
	switch {
	case !f.GetInstalled():
		return false, "fail2ban is not installed on this node"
	case !f.GetActive():
		return false, "fail2ban is not running on this node"
	case !f.GetKnown():
		return false, "fail2ban did not answer, so nothing is changed blind"
	}
	found := false
	for _, j := range f.GetJails() {
		if j.GetName() == w.jail {
			found = true
		}
	}
	if !found {
		return false, "fail2ban has no jail named " + w.jail
	}
	ips, err := f2bBannedNow(ctx, e, w.jail)
	if err != nil {
		return false, err.Error()
	}
	return containsStr(ips, w.ip.String()), ""
}

func f2bPlan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanFail2ban(c)
	if err != nil {
		return nil, err
	}
	verb := map[bool]string{true: "Ban", false: "Let back in"}[w.ban]
	p := &pb.SystemChangePlan{Summary: verb + " " + w.ip.String() + " in the " + w.jail + " jail"}
	state := func(b bool) string {
		if b {
			return "banned in " + w.jail
		}
		return "not banned in " + w.jail
	}
	banned, why := f2bProblem(ctx, e, w)
	if why != "" {
		p.Refused = why
		return p, nil
	}
	p.Before, p.After = state(banned), state(w.ban)
	switch {
	case w.ban && banned:
		p.Refused = w.ip.String() + " is already banned in " + w.jail
	case !w.ban && !banned:
		p.Refused = w.ip.String() + " is not banned in " + w.jail + ", so there is nothing to let back in"
	case w.ban:
		if r := f2bKeepsOut(ctx, e, w.ip); r != "" {
			p.Refused = w.ip.String() + " is not banned from here: " + r
		}
	}
	if p.Refused != "" {
		return p, nil
	}
	if w.ban {
		p.Steps = []string{"fail2ban-client set " + w.jail + " banip " + w.ip.String()}
		p.Warnings = append(p.Warnings, "The ban lasts until the jail's ban time runs out or it is lifted here. Banning an address that a person or another node reaches this node from cuts them off.")
	} else {
		p.Steps = []string{"fail2ban-client set " + w.jail + " unbanip " + w.ip.String()}
		p.Warnings = append(p.Warnings, "If the address keeps failing, fail2ban bans it again.")
	}
	return p, nil
}

func f2bApply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanFail2ban(c)
	if err != nil {
		return err
	}
	banned, why := f2bProblem(ctx, e, w)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	if w.ban {
		if banned {
			return fmt.Errorf("%s is already banned in %s", w.ip, w.jail)
		}
		if r := f2bKeepsOut(ctx, e, w.ip); r != "" {
			return fmt.Errorf("%s is not banned from here: %s", w.ip, r)
		}
		return s.run(ctx, []string{"fail2ban-client", "set", w.jail, "unbanip", w.ip.String()}, "fail2ban-client", "set", w.jail, "banip", w.ip.String())
	}
	if !banned {
		return fmt.Errorf("%s is not banned in %s", w.ip, w.jail)
	}
	return s.run(ctx, []string{"fail2ban-client", "set", w.jail, "banip", w.ip.String()}, "fail2ban-client", "set", w.jail, "unbanip", w.ip.String())
}

func f2bVerify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanFail2ban(c)
	if err != nil {
		return err
	}
	ips, err := f2bBannedNow(ctx, e, w.jail)
	if err != nil {
		return err
	}
	if has := containsStr(ips, w.ip.String()); has != w.ban {
		return fmt.Errorf("fail2ban reports %s %s in %s", w.ip, map[bool]string{true: "banned", false: "not banned"}[has], w.jail)
	}
	return nil
}
