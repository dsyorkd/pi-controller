package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// A network interface's MTU and static IPv4 routes through a gateway, for now: they are set on the running node
// with the ip tool and are gone at the next restart. Keeping them across restarts is different for NetworkManager,
// netplan, systemd-networkd, dhcpcd and ifupdown, and is not offered. Each change is undone by an unconfirmed
// change and by an agent that restarts in the middle of one. Nothing here is offered on a node that boots from
// the network, where a wrong route or MTU can take the root disk away.

const (
	maxRoutesShown = 200
	mtuMin         = 576
	mtuMax         = 9216
	routeMinBits   = 8
	routeMaxMetric = 9999
)

var reDev = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

type routeChange struct{}

type kroute struct {
	dest   netip.Prefix
	gw     netip.Addr // the zero Addr for a route on the link itself
	dev    string
	metric uint32
}

// readRoutes reads the IPv4 routing table from /proc/net/route, where addresses are little-endian hex. Routes that
// are down are left out.
func readRoutes(fs netFS) []kroute {
	f, err := os.Open(fs.path("/proc/net/route"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []kroute
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 8 {
			continue
		}
		flags, err1 := strconv.ParseUint(fl[3], 16, 32)
		dst, err2 := strconv.ParseUint(fl[1], 16, 32)
		gw, err3 := strconv.ParseUint(fl[2], 16, 32)
		mask, err4 := strconv.ParseUint(fl[7], 16, 32)
		metric, err5 := strconv.ParseUint(fl[6], 10, 32)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || flags&0x1 == 0 {
			continue
		}
		le := func(v uint64) netip.Addr {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], uint32(v))
			return netip.AddrFrom4(b)
		}
		bits := net.IPMask(le(mask).AsSlice())
		ones, _ := bits.Size()
		r := kroute{dest: netip.PrefixFrom(le(dst), ones), dev: fl[0], metric: uint32(metric)}
		if flags&0x2 != 0 { // RTF_GATEWAY
			r.gw = le(gw)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].dest.String()+out[i].dev < out[j].dest.String()+out[j].dev })
	return out
}

// networkRoutes is the routing table for the network view.
func networkRoutes(fs netFS) []*pb.NetworkRoute {
	var out []*pb.NetworkRoute
	for _, r := range readRoutes(fs) {
		if len(out) >= maxRoutesShown {
			break
		}
		nr := &pb.NetworkRoute{Dest: r.dest.String(), Interface: clip(r.dev, 32), Metric: r.metric}
		if r.gw.IsValid() {
			nr.Gateway = r.gw.String()
		}
		out = append(out, nr)
	}
	return out
}

type routeWanted struct {
	action string
	dev    string
	mtu    int
	dest   netip.Prefix
	via    netip.Addr
	metric int
}

func cleanRoute(c *pb.SystemChange) (routeWanted, error) {
	w := routeWanted{action: c.GetRouteAction(), dev: strings.TrimSpace(c.GetRouteDev())}
	if !reDev.MatchString(w.dev) || w.dev == "." || w.dev == ".." {
		return w, status.Error(codes.InvalidArgument, "give the interface")
	}
	switch w.action {
	case "mtu_set":
		w.mtu = int(c.GetRouteMtu())
		if w.mtu < mtuMin || w.mtu > mtuMax {
			return w, status.Errorf(codes.InvalidArgument, "the MTU is between %d and %d bytes", mtuMin, mtuMax)
		}
		return w, nil
	case "route_add", "route_del":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "mtu_set", "route_add" or "route_del"`)
	}
	p, err := netip.ParsePrefix(strings.TrimSpace(c.GetRouteDest()))
	if err != nil || !p.Addr().Is4() || p.Masked() != p {
		return w, status.Error(codes.InvalidArgument, "give the network as an IPv4 network with its prefix, with the host bits zero, for example 10.20.0.0/16")
	}
	if p.Bits() < routeMinBits || p.Bits() > 32 || p.Addr().IsLoopback() || p.Addr().IsMulticast() || p.Addr().IsLinkLocalUnicast() || p.Addr().IsUnspecified() {
		return w, status.Errorf(codes.InvalidArgument, "%s is not a network this node can route to from here (the default route and networks wider than /%d are not changed from here)", p, routeMinBits)
	}
	w.dest = p
	if v := strings.TrimSpace(c.GetRouteVia()); v != "" {
		a, err := netip.ParseAddr(v)
		if err != nil || !a.Is4() || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() {
			return w, status.Errorf(codes.InvalidArgument, "%q is not an IPv4 gateway", v)
		}
		w.via = a
	}
	if w.action == "route_add" && !w.via.IsValid() {
		return w, status.Error(codes.InvalidArgument, "give the gateway the route goes through")
	}
	if m := int(c.GetRouteMetric()); m < 0 || m > routeMaxMetric {
		return w, status.Errorf(codes.InvalidArgument, "the metric is between 0 and %d", routeMaxMetric)
	} else {
		w.metric = m
	}
	return w, nil
}

// ipRoute is one route as `ip -o route show` prints it, with the attributes this page can put back.
type ipRoute struct {
	dest   netip.Prefix
	via    netip.Addr // the zero Addr for a route on the link itself
	dev    string
	metric uint32
	proto  string
	src    string
	onlink bool
	bad    string // the first attribute that a roll back could not put back, or ""
}

// routeArgs is the ip command that adds or deletes a route. The metric is always given, so a delete never means
// "any metric".
func routeArgs(verb string, r ipRoute) []string {
	a := []string{"ip", "route", verb, r.dest.String(), "via", r.via.String(), "dev", r.dev, "metric", strconv.FormatUint(uint64(r.metric), 10)}
	if verb == "add" {
		if r.proto != "" {
			a = append(a, "proto", r.proto)
		}
		if r.src != "" {
			a = append(a, "src", r.src)
		}
		if r.onlink {
			a = append(a, "onlink")
		}
	}
	return a
}

func (w routeWanted) route() ipRoute {
	return ipRoute{dest: w.dest, via: w.via, dev: w.dev, metric: uint32(w.metric)}
}

// parseIPRoute reads one line of `ip -4 -o route show to exact <dest> dev <dev>`. bad names an attribute that is there
// but could not be put back by a rollback. It keeps reading after one, so the route can still be told apart by its
// gateway and metric.
func parseIPRoute(line, dev string) (r ipRoute) {
	f := strings.Fields(line)
	if len(f) == 0 {
		r.bad = "an empty line"
		return r
	}
	p, err := netip.ParsePrefix(f[0])
	if err != nil {
		a, err2 := netip.ParseAddr(f[0])
		if err2 != nil || !a.Is4() {
			r.bad = f[0]
			return r
		}
		p = netip.PrefixFrom(a, 32)
	}
	r.dest, r.dev = p, dev
	for i := 1; i < len(f); i++ {
		switch k := f[i]; k {
		case "onlink":
			r.onlink = true
		case "via", "dev", "metric", "proto", "src":
			if i+1 >= len(f) {
				r.bad = firstNonEmpty(r.bad, k)
				return r
			}
			i++
			v := f[i]
			switch k {
			case "via":
				a, err := netip.ParseAddr(v)
				if err != nil || !a.Is4() {
					r.bad = firstNonEmpty(r.bad, "via "+v)
				}
				r.via = a
			case "dev":
				if v != dev {
					r.bad = firstNonEmpty(r.bad, "dev "+v)
				}
			case "metric":
				m, err := strconv.ParseUint(v, 10, 32)
				if err != nil {
					r.bad = firstNonEmpty(r.bad, "metric "+v)
				}
				r.metric = uint32(m)
			case "proto":
				if !reDev.MatchString(v) {
					r.bad = firstNonEmpty(r.bad, "proto "+v)
				}
				r.proto = v
			default:
				if a, err := netip.ParseAddr(v); err != nil || !a.Is4() {
					r.bad = firstNonEmpty(r.bad, "src "+v)
				}
				r.src = v
			}
		default:
			r.bad = firstNonEmpty(r.bad, k) // an attribute, or the value of one, that this page does not know
		}
	}
	return r
}

// listRoutes reads the routes to exactly this network on this interface with the ip tool, which, unlike the kernel's
// table file, shows the preferred source and the flags.
func listRoutes(ctx context.Context, e sysEnv, dest netip.Prefix, dev string) ([]ipRoute, error) {
	out, err := e.run(ctx, "ip", "-4", "-o", "route", "show", "to", "exact", dest.String(), "dev", dev)
	if err != nil {
		return nil, fmt.Errorf("ip route show: %w", err)
	}
	var rs []ipRoute
	for _, l := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		rs = append(rs, parseIPRoute(l, dev))
	}
	return rs, nil
}

// routeMatches is the route a delete acts on: exactly one, or why not.
func routeMatches(ctx context.Context, e sysEnv, w routeWanted) (ipRoute, string) {
	rs, err := listRoutes(ctx, e, w.dest, w.dev)
	if err != nil {
		return ipRoute{}, err.Error()
	}
	var hit []ipRoute
	for _, r := range rs {
		if (w.via.IsValid() && r.via != w.via) || (w.metric > 0 && r.metric != uint32(w.metric)) {
			continue
		}
		hit = append(hit, r)
	}
	switch {
	case len(hit) == 0:
		return ipRoute{}, fmt.Sprintf("there is no route to %s through %s", w.dest, w.dev)
	case len(hit) > 1:
		return ipRoute{}, fmt.Sprintf("%d routes to %s through %s match, so it is not clear which one to remove. Give the gateway and a metric above 0 that tell them apart; a route with metric 0 beside another one is not removed from here", len(hit), w.dest, w.dev)
	case !hit[0].via.IsValid():
		return ipRoute{}, "that is the route for a network the node is directly on, which comes with its address and is not removed from here"
	case hit[0].bad != "":
		return ipRoute{}, fmt.Sprintf("the route to %s through %s carries %q, which a roll back could not put back exactly, so it is not removed from here", w.dest, w.dev, hit[0].bad)
	}
	return hit[0], ""
}

func devMTU(e sysEnv, dev string) int {
	n, _ := strconv.Atoi(readTrimmed(e.fs.path("/sys/class/net/" + dev + "/mtu")))
	return n
}

// routeRefusal says why the change cannot be made, or "".
func routeRefusal(ctx context.Context, e sysEnv, w routeWanted) string {
	switch {
	case !e.has("ip"):
		return "the ip tool is not installed on this node"
	case !pathExists(e.fs.path("/sys/class/net/" + w.dev)):
		return "this node has no interface called " + w.dev
	case w.dev == "lo":
		return "the loopback interface is not changed from here"
	}
	if netboot, why := detectNetboot(e.fs); netboot {
		return "this node boots from the network (" + why + "); a wrong route or MTU could cut it off from its root disk, so neither is changed from here"
	}
	switch w.action {
	case "mtu_set":
		return mtuRefusal(e, w)
	case "route_add":
		return routeAddRefusal(e, w)
	}
	return routeDelRefusal(ctx, e, w)
}

func mtuRefusal(e sysEnv, w routeWanted) string {
	if why := netStacked(e, w.dev); why != "" {
		return why
	}
	cur := devMTU(e, w.dev)
	switch {
	case cur == 0:
		return "the MTU of " + w.dev + " could not be read"
	case cur == w.mtu:
		return "the MTU of " + w.dev + " is already " + strconv.Itoa(cur)
	case w.mtu < 1280 && pathExists(e.fs.path("/proc/sys/net/ipv6/conf/"+w.dev)) && readTrimmed(e.fs.path("/proc/sys/net/ipv6/conf/"+w.dev+"/disable_ipv6")) == "0":
		return "IPv6 needs an MTU of at least 1280 and is on for " + w.dev + ", so a smaller one is not set from here"
	}
	return ""
}

func routeAddRefusal(e sysEnv, w routeWanted) string {
	table := readRoutes(e.fs)
	linked := false
	for _, r := range table {
		if r.gw.IsValid() {
			if r.dest == w.dest && r.dev == w.dev && r.gw == w.via && r.metric == uint32(w.metric) {
				return "that route is already there"
			}
			continue
		}
		if r.dest.Contains(w.via) && r.dev == w.dev {
			linked = true
		}
		if r.dest.Overlaps(w.dest) && w.dest.Bits() >= r.dest.Bits() {
			return fmt.Sprintf("%s lies inside %s, a network this node is directly on (%s), so a route there would take over its own local traffic", w.dest, r.dest, r.dev)
		}
	}
	if !linked {
		return fmt.Sprintf("the gateway %s is not on a network that %s is directly on, so the node could not reach it", w.via, w.dev)
	}
	if w.dest.Contains(w.via) {
		return "the gateway lies inside the network it would route to"
	}
	return ""
}

func routeDelRefusal(ctx context.Context, e sysEnv, w routeWanted) string {
	_, why := routeMatches(ctx, e, w)
	return why
}

func (routeChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanRoute(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{Refused: routeRefusal(ctx, e, w)}
	lasts := "This lasts until the node restarts: what the node's network settings say comes back then. If the node does not confirm in time, it is put back by itself."
	switch w.action {
	case "mtu_set":
		cur := devMTU(e, w.dev)
		p.Summary = fmt.Sprintf("Set the MTU of %s to %d until the node restarts", w.dev, w.mtu)
		p.Before, p.After = fmt.Sprintf("MTU of %s: %d", w.dev, cur), fmt.Sprintf("MTU of %s: %d", w.dev, w.mtu)
		p.Steps = []string{fmt.Sprintf("ip link set dev %s mtu %d", w.dev, w.mtu)}
		p.Warnings = append(mtuWarnings(e, w, cur), lasts)
		p.NeedsAck = p.Refused == "" && (w.mtu > cur || routeOnDefault(e, w.dev))
		if p.NeedsAck && !c.GetAckRisk() {
			p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
		}
	case "route_add":
		p.Summary = fmt.Sprintf("Route %s through %s on %s until the node restarts", w.dest, w.via, w.dev)
		p.Before, p.After = "no such route", fmt.Sprintf("%s via %s dev %s", w.dest, w.via, w.dev)
		p.Steps = []string{strings.Join(routeArgs("add", w.route()), " ")}
		p.Warnings = append(routeAddWarnings(e, w), lasts)
	default:
		p.Summary = fmt.Sprintf("Remove the route to %s on %s until the node restarts", w.dest, w.dev)
		p.Before, p.After = "the route is there", "no route to "+w.dest.String()+" through "+w.dev
		if r, why := routeMatches(ctx, e, w); why == "" {
			p.Before = strings.Join(routeArgs("add", r)[3:], " ")
			p.Steps = []string{strings.Join(routeArgs("del", r), " ")}
		}
		p.Warnings = []string{"Traffic to " + w.dest.String() + " then follows the default route, or has none. A network manager or DHCP lease may add the route again by itself. " + lasts}
	}
	return p, nil
}

func routeOnDefault(e sysEnv, dev string) bool {
	_, d := parseDefaultRoute(e.fs)
	return d == dev
}

func mtuWarnings(e sysEnv, w routeWanted, cur int) []string {
	out := []string{"The MTU must match what the other end of the link accepts. Small packets (a ping, a login, the controller's own confirmation) can keep working while large transfers silently fail, so a wrong MTU can pass the confirmation and still break the node."}
	if w.mtu > cur {
		out = append(out, fmt.Sprintf("Raising it to %d only works if every device on the link, such as the switch, accepts it, and the network card must support it.", w.mtu))
	}
	if routeOnDefault(e, w.dev) {
		out = append(out, w.dev+" carries the node's default route, so every connection the node has goes through it.")
	}
	return out
}

func routeAddWarnings(e sysEnv, w routeWanted) []string {
	out := []string{fmt.Sprintf("From now on the node sends traffic for %s through %s. If that gateway does not know the way, the node cannot reach those addresses until the route is removed.", w.dest, w.via)}
	for _, d := range parseResolvConf(e.fs) {
		if a, err := netip.ParseAddr(d); err == nil && w.dest.Contains(a) {
			out = append(out, "The DNS server "+d+" is inside this network, so name lookups would go through the new route too.")
		}
	}
	if gw, _ := parseDefaultRoute(e.fs); gw != "" {
		if a, err := netip.ParseAddr(gw); err == nil && w.dest.Contains(a) {
			out = append(out, "The node's own default gateway is inside this network.")
		}
	}
	return out
}

func (routeChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanRoute(c)
	if err != nil {
		return err
	}
	pl, err := routeChange{}.plan(ctx, e, c)
	if err != nil {
		return err
	}
	if pl.Refused != "" {
		return fmt.Errorf("%s", pl.Refused)
	}
	if pl.NeedsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this change has a warning; confirm that you have read it")
	}
	switch w.action {
	case "mtu_set":
		old := strconv.Itoa(devMTU(e, w.dev))
		return s.run(ctx, []string{"ip", "link", "set", "dev", w.dev, "mtu", old}, "ip", "link", "set", "dev", w.dev, "mtu", strconv.Itoa(w.mtu))
	case "route_add":
		return s.run(ctx, routeArgs("del", w.route()), routeArgs("add", w.route())...)
	}
	r, why := routeMatches(ctx, e, w)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	return s.run(ctx, routeArgs("add", r), routeArgs("del", r)...)
}

func (routeChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanRoute(c)
	if err != nil {
		return err
	}
	switch w.action {
	case "mtu_set":
		if got := devMTU(e, w.dev); got != w.mtu {
			return fmt.Errorf("%s has the MTU %d, not %d", w.dev, got, w.mtu)
		}
	case "route_add":
		for _, r := range readRoutes(e.fs) {
			if r.dest == w.dest && r.dev == w.dev && r.gw == w.via && r.metric == uint32(w.metric) {
				return nil
			}
		}
		return fmt.Errorf("the node's routing table has no route to %s through %s", w.dest, w.via)
	default:
		rs, err := listRoutes(ctx, e, w.dest, w.dev)
		if err != nil {
			return err
		}
		for _, r := range rs {
			if (!w.via.IsValid() || r.via == w.via) && (w.metric == 0 || r.metric == uint32(w.metric)) {
				return fmt.Errorf("the route to %s is still there", w.dest)
			}
		}
	}
	return nil
}
