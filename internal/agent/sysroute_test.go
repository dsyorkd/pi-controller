package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func hexLE(a netip.Addr) string {
	b := a.As4()
	return fmt.Sprintf("%08X", binary.LittleEndian.Uint32(b[:]))
}

// routeNode is a node on 192.168.4.0/24 (eth0, gateway 192.168.4.1) with a second network on eth1. Its routing table and
// MTUs follow the ip commands the changes run.
type routeNode struct {
	*changeEnv
	rows  []kroute
	extra map[string]string // what `ip route show` prints besides the gateway and metric, by routeKey
}

func routeKey(r kroute) string { return fmt.Sprintf("%s|%s|%s|%d", r.dest, r.dev, r.gw, r.metric) }

func (n *routeNode) write(t *testing.T) {
	var b strings.Builder
	b.WriteString("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n")
	for _, r := range n.rows {
		gw, flags := netip.AddrFrom4([4]byte{}), 1
		if r.gw.IsValid() {
			gw, flags = r.gw, 3
		}
		mask := net.CIDRMask(r.dest.Bits(), 32)
		m := netip.AddrFrom4([4]byte(mask))
		fmt.Fprintf(&b, "%s\t%s\t%s\t%04X\t0\t0\t%d\t%s\t0\t0\t0\n", r.dev, hexLE(r.dest.Addr()), hexLE(gw), flags, r.metric, hexLE(m))
	}
	writeFile(t, n.fs.root, "proc/net/route", b.String())
}

func newRouteNode(t *testing.T) *routeNode {
	t.Helper()
	n := &routeNode{changeEnv: newChangeEnv(t, "ip"), extra: map[string]string{}}
	pre := netip.MustParsePrefix
	n.rows = []kroute{
		{dest: pre("0.0.0.0/0"), gw: netip.MustParseAddr("192.168.4.1"), dev: "eth0", metric: 100},
		{dest: pre("192.168.4.0/24"), dev: "eth0", metric: 100},
		{dest: pre("172.16.0.0/24"), dev: "eth1"},
		{dest: pre("10.9.0.0/16"), gw: netip.MustParseAddr("172.16.0.5"), dev: "eth1"},
	}
	n.write(t)
	writeFile(t, n.fs.root, "sys/class/net/eth0/mtu", "1500\n")
	writeFile(t, n.fs.root, "sys/class/net/eth1/mtu", "1500\n")
	writeFile(t, n.fs.root, "etc/resolv.conf", "nameserver 192.168.4.1\nnameserver 10.20.5.5\n")
	inner := n.run
	n.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := inner(ctx, name, args...)
		if name != "ip" || err != nil {
			return out, err
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		switch {
		case len(args) >= 9 && args[0] == "-4" && args[3] == "show":
			var b strings.Builder
			for _, r := range n.rows {
				if r.dest.String() != args[6] || r.dev != args[8] {
					continue
				}
				b.WriteString(r.dest.String())
				if r.gw.IsValid() {
					b.WriteString(" via " + r.gw.String())
				}
				if x := n.extra[routeKey(r)]; x != "" {
					b.WriteString(" " + x)
				}
				if r.metric > 0 {
					fmt.Fprintf(&b, " metric %d", r.metric)
				}
				b.WriteString(" \n")
			}
			return []byte(b.String()), nil
		case len(args) >= 6 && args[0] == "link" && args[1] == "set":
			writeFile(t, n.fs.root, "sys/class/net/"+args[3]+"/mtu", args[5]+"\n")
		case len(args) >= 9 && args[0] == "route":
			m, _ := strconv.ParseUint(args[8], 10, 32)
			r := kroute{dest: netip.MustParsePrefix(args[2]), gw: netip.MustParseAddr(args[4]), dev: args[6], metric: uint32(m)}
			if args[1] == "add" {
				n.rows = append(n.rows, r)
				n.extra[routeKey(r)] = strings.Join(args[9:], " ")
			} else {
				for i, x := range n.rows {
					if x == r {
						n.rows = append(n.rows[:i:i], n.rows[i+1:]...)
						delete(n.extra, routeKey(r))
						break
					}
				}
			}
			n.write(t)
		}
		return out, err
	}
	return n
}

func routeAdd(dest, via, dev string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "route", RouteAction: "route_add", RouteDest: dest, RouteVia: via, RouteDev: dev}
}
func routeDel(dest, via, dev string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "route", RouteAction: "route_del", RouteDest: dest, RouteVia: via, RouteDev: dev}
}
func mtuSet(dev string, mtu int32) *pb.SystemChange {
	return &pb.SystemChange{Kind: "route", RouteAction: "mtu_set", RouteDev: dev, RouteMtu: mtu}
}

func TestTheRoutingTableIsReadFromTheKernelAndShownInTheNetworkView(t *testing.T) {
	n := newRouteNode(t)
	rs := readRoutes(n.fs)
	require.Len(t, rs, 4)
	got := networkRoutes(n.fs)
	require.Len(t, got, 4)
	var def *pb.NetworkRoute
	for _, r := range got {
		if r.Dest == "0.0.0.0/0" {
			def = r
		}
	}
	require.NotNil(t, def)
	assert.Equal(t, "192.168.4.1", def.Gateway)
	assert.Equal(t, "eth0", def.Interface)
	assert.Equal(t, uint32(100), def.Metric)
}

func TestRouteRequestsAreChecked(t *testing.T) {
	n := newRouteNode(t)
	for _, c := range []*pb.SystemChange{
		{Kind: "route", RouteAction: "x", RouteDev: "eth0"},
		mtuSet("eth0", 100), mtuSet("eth0", 99999), mtuSet("", 1400), mtuSet("a b", 1400), mtuSet("../x", 1400),
		routeAdd("10.20.0.0/16", "", "eth0"), routeAdd("10.20.0.1/16", "172.16.0.5", "eth1"), routeAdd("0.0.0.0/0", "172.16.0.5", "eth1"),
		routeAdd("10.0.0.0/4", "172.16.0.5", "eth1"), routeAdd("127.0.0.0/8", "172.16.0.5", "eth1"), routeAdd("10.20.0.0/16", "nope", "eth1"),
		routeAdd("10.20.0.0/16", "172.16.0.5", "eth1\x00x"),
	} {
		_, err := routeChange{}.plan(context.Background(), n.sysEnv, c)
		assert.Error(t, err, c.String())
	}
	bad := routeAdd("10.20.0.0/16", "172.16.0.5", "eth1")
	bad.RouteMetric = 100000
	_, err := routeChange{}.plan(context.Background(), n.sysEnv, bad)
	assert.Error(t, err)
}

func TestRouteRefusals(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	why := func(c *pb.SystemChange) string {
		p, err := routeChange{}.plan(ctx, n.sysEnv, c)
		require.NoError(t, err)
		return p.Refused
	}
	assert.Contains(t, why(routeAdd("10.20.0.0/16", "172.16.0.5", "eth9")), "no interface")
	assert.Contains(t, why(routeAdd("10.20.0.0/16", "172.16.0.5", "lo")), "no interface") // lo has no sysfs entry here
	assert.Contains(t, why(routeAdd("10.20.0.0/16", "10.99.0.1", "eth1")), "not on a network")
	assert.Contains(t, why(routeAdd("192.168.4.0/25", "192.168.4.1", "eth0")), "take over its own local traffic")
	assert.Contains(t, why(routeAdd("172.16.0.0/24", "172.16.0.5", "eth1")), "take over its own local traffic")
	assert.Contains(t, why(routeAdd("10.9.0.0/16", "172.16.0.5", "eth1")), "already there")
	assert.Empty(t, why(routeAdd("10.20.0.0/16", "172.16.0.5", "eth1")))
	assert.Empty(t, why(routeAdd("10.9.0.0/16", "172.16.0.6", "eth1")), "a second route through another gateway is a different route")
	assert.Contains(t, why(routeDel("192.168.4.0/24", "", "eth0")), "directly on")
	assert.Contains(t, why(routeDel("10.77.0.0/16", "", "eth1")), "no route")
	assert.Contains(t, why(routeDel("10.9.0.0/16", "9.9.9.9", "eth1")), "no route")
	assert.Empty(t, why(routeDel("10.9.0.0/16", "", "eth1")))
	assert.Contains(t, why(mtuSet("eth0", 1500)), "already 1500")
	assert.Empty(t, why(mtuSet("eth0", 1400)))

	// a stacked interface is not touched
	writeFile(t, n.fs.root, "sys/class/net/eth1/upper_br0/.keep", "")
	assert.Contains(t, why(mtuSet("eth1", 1400)), "built on it")

	// IPv6 would break below 1280
	writeFile(t, n.fs.root, "proc/sys/net/ipv6/conf/eth0/disable_ipv6", "0\n")
	assert.Contains(t, why(mtuSet("eth0", 1000)), "IPv6")

	// a node that boots from the network is refused for everything
	writeFile(t, n.fs.root, "proc/self/mounts", "192.168.4.5:/export / nfs rw 0 0\n")
	netboot, _ := detectNetboot(n.fs)
	require.True(t, netboot)
	assert.Contains(t, why(mtuSet("eth0", 1400)), "boots from the network")
	assert.Contains(t, why(routeAdd("10.20.0.0/16", "172.16.0.5", "eth1")), "boots from the network")
	assert.Contains(t, why(routeDel("10.9.0.0/16", "", "eth1")), "boots from the network")

	bare := fakeEnv(t, nil, nil)
	p, _ := routeChange{}.plan(ctx, bare, mtuSet("eth0", 1400))
	assert.Contains(t, p.Refused, "ip tool")
}

func TestMTUChangesNeedTheTickWhenRaisedOrOnTheDefaultLink(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	p, _ := routeChange{}.plan(ctx, n.sysEnv, mtuSet("eth1", 1400))
	assert.False(t, p.NeedsAck, "lowering on a side link needs no tick")
	assert.Contains(t, strings.Join(p.Warnings, " "), "lasts until the node restarts")
	p, _ = routeChange{}.plan(ctx, n.sysEnv, mtuSet("eth1", 9000))
	assert.True(t, p.NeedsAck)
	assert.Contains(t, strings.Join(p.Warnings, " "), "every device on the link")
	p, _ = routeChange{}.plan(ctx, n.sysEnv, mtuSet("eth0", 1400))
	assert.True(t, p.NeedsAck, "the default link carries everything")
	assert.Contains(t, strings.Join(p.Warnings, " "), "default route")
	assert.Equal(t, 0, len(n.commands()), "a plan runs nothing")
	_, err := newChanges(t).apply(ctx, n.sysEnv, mtuSet("eth0", 1400), 60)
	assert.Error(t, err, "applying without the tick is refused")
	ticked := mtuSet("eth0", 1400)
	ticked.AckRisk = true
	_, err = newChanges(t).apply(ctx, n.sysEnv, ticked, 60)
	assert.NoError(t, err)
}

func TestARouteIsAddedAndPutBackUnlessConfirmed(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	c := newChanges(t)
	req := routeAdd("10.20.0.0/16", "172.16.0.5", "eth1")
	req.RouteMetric = 50
	p, _ := routeChange{}.plan(ctx, n.sysEnv, req)
	assert.Contains(t, strings.Join(p.Warnings, " "), "DNS server 10.20.5.5 is inside")
	ch, err := c.apply(ctx, n.sysEnv, req, 1)
	require.NoError(t, err)
	assert.Contains(t, n.commands(), "ip route add 10.20.0.0/16 via 172.16.0.5 dev eth1 metric 50")
	require.NoError(t, routeChange{}.verify(ctx, n.sysEnv, req))
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Contains(t, n.commands(), "ip route del 10.20.0.0/16 via 172.16.0.5 dev eth1 metric 50")
	assert.Error(t, routeChange{}.verify(ctx, n.sysEnv, req), "the route is gone again")
	assert.Len(t, readRoutes(n.fs), 4)
}

func TestARouteIsRemovedAndRestoredWithItsOwnMetric(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	n.rows[3].metric = 7
	n.write(t)
	c := newChanges(t)
	del := routeDel("10.9.0.0/16", "", "eth1")
	ch, err := c.apply(ctx, n.sysEnv, del, 1)
	require.NoError(t, err)
	assert.Contains(t, n.commands(), "ip route del 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 7")
	require.NoError(t, routeChange{}.verify(ctx, n.sysEnv, del))
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Contains(t, n.commands(), "ip route add 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 7")
	back := readRoutes(n.fs)
	require.Len(t, back, 4)
	found := false
	for _, r := range back {
		found = found || (r.dest.String() == "10.9.0.0/16" && r.metric == 7 && r.gw.String() == "172.16.0.5")
	}
	assert.True(t, found, "the route is back exactly as it was")
}

func TestAnUnconfirmedMTUGoesBack(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	c := newChanges(t)
	ch, err := c.apply(ctx, n.sysEnv, mtuSet("eth1", 1400), 1)
	require.NoError(t, err)
	assert.Equal(t, 1400, devMTU(n.sysEnv, "eth1"))
	require.NoError(t, routeChange{}.verify(ctx, n.sysEnv, mtuSet("eth1", 1400)))
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, 1500, devMTU(n.sysEnv, "eth1"))
}

func TestARouteWithTheLargestMetricIsStillSeenAndChecked(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	n.rows[3].metric = 4294967295
	n.write(t)
	var seen bool
	for _, r := range networkRoutes(n.fs) {
		if r.Dest == "10.9.0.0/16" {
			seen = true
			assert.Equal(t, uint32(4294967295), r.Metric)
		}
	}
	assert.True(t, seen, "the route is in the network view")
	assert.Len(t, readRoutes(n.fs), 4)
	// it is found, so it can be removed (it is the only one to that network) and is put back with its metric
	c := newChanges(t)
	ch, err := c.apply(ctx, n.sysEnv, routeDel("10.9.0.0/16", "", "eth1"), 1)
	require.NoError(t, err)
	assert.Contains(t, n.commands(), "ip route del 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 4294967295")
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Contains(t, n.commands(), "ip route add 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 4294967295")
	var back uint32
	for _, r := range readRoutes(n.fs) {
		if r.dest.String() == "10.9.0.0/16" {
			back = r.metric
		}
	}
	assert.Equal(t, uint32(4294967295), back)
}

func TestARouteThatHasASourceAddressOrFlagsComesBackExactly(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	key := routeKey(n.rows[3])
	n.extra[key] = "proto static src 172.16.0.1 onlink"
	c := newChanges(t)
	ch, err := c.apply(ctx, n.sysEnv, routeDel("10.9.0.0/16", "", "eth1"), 1)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Contains(t, n.commands(), "ip route add 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 0 proto static src 172.16.0.1 onlink")
	assert.Equal(t, "proto static src 172.16.0.1 onlink", n.extra[key], "the route has all it had")
}

func TestARouteWithAnAttributeThatCannotBePutBackIsNotRemoved(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	for _, extra := range []string{"scope link", "realm 5", "table 100", "mtu 1400", "linkdown", "nexthop"} {
		n.extra[routeKey(n.rows[3])] = extra
		p, err := routeChange{}.plan(ctx, n.sysEnv, routeDel("10.9.0.0/16", "", "eth1"))
		require.NoError(t, err)
		assert.Contains(t, p.Refused, "could not put back exactly", extra)
		assert.Contains(t, p.Refused, strings.Fields(extra)[0], extra)
	}
	for _, c := range n.commands() {
		assert.NotContains(t, c, "route del", "nothing was removed")
	}
}

func TestTwoRoutesThatDifferOnlyInMetricAreToldApartAndNeverGuessed(t *testing.T) {
	ctx := context.Background()
	n := newRouteNode(t)
	n.rows[3].metric = 7
	n.rows = append(n.rows, kroute{dest: n.rows[3].dest, gw: n.rows[3].gw, dev: "eth1", metric: 9})
	n.write(t)
	p, _ := routeChange{}.plan(ctx, n.sysEnv, routeDel("10.9.0.0/16", "", "eth1"))
	assert.Contains(t, p.Refused, "2 routes")
	for _, m := range []int32{7, 9} {
		del := routeDel("10.9.0.0/16", "172.16.0.5", "eth1")
		del.RouteMetric = m
		p, _ = routeChange{}.plan(ctx, n.sysEnv, del)
		require.Empty(t, p.Refused)
		assert.Contains(t, p.Steps[0], fmt.Sprintf("metric %d", m), "the plan shows the route that will be removed")
	}
	c := newChanges(t)
	del := routeDel("10.9.0.0/16", "172.16.0.5", "eth1")
	del.RouteMetric = 9
	st, err := c.apply(ctx, n.sysEnv, del, 60)
	require.NoError(t, err)
	_, err = c.confirm(n.sysEnv, st.ChangeId)
	require.NoError(t, err)
	assert.Contains(t, n.commands(), "ip route del 10.9.0.0/16 via 172.16.0.5 dev eth1 metric 9")
	rest := 0
	for _, r := range readRoutes(n.fs) {
		if r.dest.String() == "10.9.0.0/16" {
			rest++
			assert.Equal(t, uint32(7), r.metric, "the other route is left alone")
		}
	}
	assert.Equal(t, 1, rest)
	require.NoError(t, routeChange{}.verify(ctx, n.sysEnv, del))
}

func TestTheRouteOfADirectlyConnectedNetworkIsRefusedAsThatEvenWithItsKernelAttributes(t *testing.T) {
	n := newRouteNode(t)
	n.extra[routeKey(n.rows[1])] = "proto kernel scope link src 192.168.4.12"
	p, err := routeChange{}.plan(context.Background(), n.sysEnv, routeDel("192.168.4.0/24", "", "eth0"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "directly on")
}
