package agent

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const changeKindNetwork = "network"

// notNMReason says plainly why a node's network cannot be changed from here,
// naming what the node uses when that can be told.
func notNMReason(e sysEnv) string {
	var what string
	switch {
	case pathExists(e.fs.path("/etc/netplan")):
		what = "netplan"
	case pathExists(e.fs.path("/etc/systemd/network")) || pathExists(e.fs.path("/run/systemd/netif")):
		what = "systemd-networkd"
	case pathExists(e.fs.path(dhcpcdFile)) && e.has("dhcpcd"):
		what = "dhcpcd (/etc/dhcpcd.conf)"
	case pathExists(e.fs.path("/etc/network/interfaces")):
		what = "ifupdown (/etc/network/interfaces)"
	}
	if what == "" {
		return "this node's network is not managed by NetworkManager, netplan, systemd-networkd, dhcpcd or ifupdown, and only those are supported for network changes so far"
	}
	return "this node's network is set up with " + what + ". " + what + " could not be used for a change here (its tool is missing or not running); NetworkManager, netplan, systemd-networkd, dhcpcd and ifupdown are supported"
}

// nmTarget finds the NetworkManager connection a change is about and reads it.
func nmTarget(ctx context.Context, e sysEnv, dev string) (nmConn, nmIPv4, string) {
	if !e.has(nmcli) {
		if pathExists(e.fs.path("/run/NetworkManager")) {
			return nmConn{}, nmIPv4{}, "NetworkManager is in use here but the nmcli tool is not installed, so its connections cannot be changed"
		}
		return nmConn{}, nmIPv4{}, notNMReason(e)
	}
	if !nmRunning(ctx, e) {
		return nmConn{}, nmIPv4{}, notNMReason(e)
	}
	conn, err := nmFor(ctx, e, dev)
	if err != nil {
		return nmConn{}, nmIPv4{}, err.Error() + "; only an interface that NetworkManager has brought up can be changed"
	}
	cur, err := nmReadIPv4(ctx, e, conn.UUID)
	if err != nil {
		return nmConn{}, nmIPv4{}, "the connection's settings could not be read (" + err.Error() + ")"
	}
	if cur.Method != "auto" && cur.Method != "manual" {
		return nmConn{}, nmIPv4{}, "the connection on " + dev + " uses the IPv4 method \"" + cur.Method + "\", which is not changed from here"
	}
	return conn, cur, ""
}

// ---- network device (IPv4 method, address, gateway) -----------------------

type networkChange struct{}

// wanted is a validated request for one interface.
type netWanted struct {
	Dev     string
	Method  string // auto or manual
	Address netip.Prefix
	Gateway netip.Addr
}

func cleanNetwork(c *pb.SystemChange) (netWanted, error) {
	w := netWanted{Dev: strings.TrimSpace(c.GetInterface())}
	if w.Dev == "" || len(w.Dev) > 15 || strings.ContainsAny(w.Dev, " /:\\\x00") {
		return w, status.Error(codes.InvalidArgument, "give the interface to change")
	}
	switch c.GetIpv4Method() {
	case "dhcp":
		w.Method = "auto"
		return w, nil
	case "static":
		w.Method = "manual"
	default:
		return w, status.Error(codes.InvalidArgument, `the method must be "dhcp" or "static"`)
	}
	p, err := netip.ParsePrefix(strings.TrimSpace(c.GetIpv4Address()))
	if err != nil || !p.Addr().Is4() {
		return w, status.Error(codes.InvalidArgument, "give the address as an IPv4 address with its prefix, for example 192.168.4.20/24")
	}
	a := p.Addr()
	if p.Bits() < 8 || p.Bits() > 30 || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.IsLinkLocalUnicast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return w, status.Errorf(codes.InvalidArgument, "%s cannot be an address for this node", p)
	}
	w.Address = p
	if g := strings.TrimSpace(c.GetIpv4Gateway()); g != "" {
		gw, err := netip.ParseAddr(g)
		if err != nil || !gw.Is4() {
			return w, status.Errorf(codes.InvalidArgument, "%q is not an IPv4 gateway", g)
		}
		if gw == a || !p.Masked().Contains(gw) {
			return w, status.Errorf(codes.InvalidArgument, "the gateway %s must be another address on the same network as %s", gw, p)
		}
		w.Gateway = gw
	}
	return w, nil
}

func describeIPv4(v nmIPv4) string {
	if v.Method == "auto" {
		return "DHCP"
	}
	if len(v.Addresses) == 0 {
		return "no IPv4 address"
	}
	s := "static " + strings.Join(v.Addresses, ", ")
	if v.Gateway != "" {
		s += " via " + v.Gateway
	}
	return s
}

func (w netWanted) describe() string {
	if w.Method == "auto" {
		return "DHCP"
	}
	s := "static " + w.Address.String()
	if w.Gateway.IsValid() {
		s += " via " + w.Gateway.String()
	}
	return s
}

func (w netWanted) gatewayString() string {
	if !w.Gateway.IsValid() {
		return ""
	}
	return w.Gateway.String()
}

// keepsAddress says whether a change leaves the interface on the address and
// gateway it has.
func (w netWanted) keepsAddress(cur nmIPv4) bool {
	if w.Method != "manual" {
		return false
	}
	if len(cur.Addresses) == 0 || cur.Method != "manual" {
		return false // the DHCP lease is not known to survive
	}
	return cur.Addresses[0] == w.Address.String() && cur.Gateway == w.gatewayString()
}

// pinsLiveAddress is true for "make the address DHCP gave me fixed": the same
// address, and the same default gateway.
func (w netWanted) pinsLiveAddress(ctx context.Context, e sysEnv, be netBackend, cur nmIPv4) bool {
	if w.Method != "manual" || cur.Method != "auto" {
		return false
	}
	live, err := be.live(ctx, e, w.Dev)
	if err != nil || !containsStr(live, w.Address.String()) {
		return false
	}
	gw, _ := parseDefaultRoute(e.fs)
	return w.gatewayString() == gw
}

func (networkChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanNetwork(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{Summary: "Change the network settings of " + w.Dev, After: w.describe()}
	be, cur, why := netTarget(ctx, e, w.Dev)
	if why != "" {
		p.Refused = why
		return p, nil
	}
	p.Before = describeIPv4(cur)
	g := guardFor(ctx, e, w.Dev)
	if len(g.Hard) > 0 {
		p.Refused = w.Dev + " is not changed from here: " + strings.Join(g.Hard, "; ") + ". Change it from the node's console."
		return p, nil
	}
	// The interface the default route leaves by keeps its way out: a fixed
	// address needs the gateway the node has now, or the route would be dropped.
	if gw, defDev := parseDefaultRoute(e.fs); defDev == w.Dev && w.Method == "manual" && gw != "" && w.gatewayString() != gw {
		p.Refused = w.Dev + " carries this node's default route, so a fixed address must keep its gateway " + gw + "; without it the node would lose its way out"
		return p, nil
	}
	if p.Before == p.After {
		p.Refused = w.Dev + " is already set that way"
		return p, nil
	}
	if len(g.Soft) > 0 {
		reason := "it matters to this node: " + strings.Join(g.Soft, "; ")
		// Moving the address of an interface the controller or the cluster uses
		// would cut it off from the one thing that could confirm the change, so
		// only what keeps today's address is allowed: pinning the DHCP address
		// it has now, or changing nothing about the address.
		if !w.keepsAddress(cur) && !w.pinsLiveAddress(ctx, e, be, cur) {
			p.Refused = w.Dev + " " + reason + ". Changing its address, gateway or method would cut this node off, so it is refused; only today's address can be kept as it is"
			return p, nil
		}
		if !c.GetAllowPath() {
			p.Refused = w.Dev + " " + reason + ". Say that you understand this node could lose its connection (it rolls back by itself if not confirmed) to go on"
			return p, nil
		}
		p.Warnings = append(p.Warnings, w.Dev+" "+reason+". If the controller cannot reach the node after this, the change is rolled back by itself.")
	}
	p.Steps = be.steps(w.Dev)
	p.Warnings = append(p.Warnings, "A change to the address of a node that other nodes or DNS names point at breaks those until they are updated.")
	return p, nil
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (networkChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, _ := cleanNetwork(c)
	be, cur, why := netTarget(ctx, e, w.Dev)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	next := cur
	next.Method = w.Method
	if w.Method == "manual" {
		next.Addresses = []string{w.Address.String()}
		next.Gateway = ""
		if w.Gateway.IsValid() {
			next.Gateway = w.Gateway.String()
		}
	} else {
		next.Addresses, next.Gateway = nil, ""
	}
	return be.set(ctx, e, s, w.Dev, cur, next)
}

func (networkChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	w, _ := cleanNetwork(c)
	be := netBackendFor(ctx, e)
	if be == nil {
		return fmt.Errorf("no tool that manages this node's network was found")
	}
	now, err := be.saved(ctx, e, w.Dev)
	if err != nil {
		return err
	}
	if now.Method != w.Method {
		return fmt.Errorf("the connection did not take the new method")
	}
	// A reapply takes a moment to show in NetworkManager's view (measured on a
	// real one: empty for about a second), so wait for it before judging.
	deadline := time.Now().Add(verifyWait)
	for {
		live, err := be.live(ctx, e, w.Dev)
		if err != nil {
			return err
		}
		switch {
		case w.Method == "manual" && containsStr(live, w.Address.String()):
			return nil
		case w.Method == "auto" && len(live) > 0:
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if w.Method == "manual" {
				return fmt.Errorf("%s did not get the address %s (it has %s)", w.Dev, w.Address, strings.Join(live, ", "))
			}
			return fmt.Errorf("%s has no address after switching to DHCP", w.Dev)
		}
		time.Sleep(verifyEvery)
	}
}

// How long verify waits for the device to show its new address; variables for tests.
var (
	verifyWait  = 10 * time.Second
	verifyEvery = 500 * time.Millisecond
)

// ---- DNS through NetworkManager --------------------------------------------

// nmDNSDev picks the interface whose connection holds the DNS settings: the
// one named, else the one the default route leaves by.
func nmDNSDev(e sysEnv, c *pb.SystemChange) string {
	if d := strings.TrimSpace(c.GetInterface()); d != "" {
		return d
	}
	_, dev := parseDefaultRoute(e.fs)
	return dev
}

func nmDNSPlan(ctx context.Context, e sysEnv, c *pb.SystemChange, p *pb.SystemChangePlan, servers, search []string) {
	dev := nmDNSDev(e, c)
	if dev == "" {
		p.Refused = "DNS on this node is managed by NetworkManager, and there is no default route to say which connection holds it; name the interface"
		return
	}
	_, cur, why := nmTarget(ctx, e, dev)
	if why != "" {
		p.Refused = why
		return
	}
	p.Before = strings.Join(cur.DNS, ", ") + searchSuffix(cur.Search)
	if len(cur.DNS) == 0 {
		p.Before = "from DHCP (" + strings.Join(parseResolvConf(e.fs), ", ") + ")"
	}
	p.Steps = []string{"set the DNS servers on the NetworkManager connection of " + dev + ", and stop using the ones DHCP offers", "apply it to the running device without taking the link down"}
}

func nmDNSApply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper, servers, search []string) error {
	dev := nmDNSDev(e, c)
	conn, cur, why := nmTarget(ctx, e, dev)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	next := cur
	next.DNS, next.Search, next.IgnoreAutoDNS = servers, search, true
	return nmSet(ctx, s, conn, cur, next)
}

func nmDNSVerify(ctx context.Context, e sysEnv, c *pb.SystemChange, servers []string) error {
	conn, err := nmFor(ctx, e, nmDNSDev(e, c))
	if err != nil {
		return err
	}
	now, err := nmReadIPv4(ctx, e, conn.UUID)
	if err != nil {
		return err
	}
	if strings.Join(now.DNS, ",") != strings.Join(servers, ",") {
		return fmt.Errorf("the connection holds %s, not the servers asked for", strings.Join(now.DNS, ", "))
	}
	return nil
}
