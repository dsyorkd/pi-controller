package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/peer"
)

const nmcli = "nmcli"

// nmConn is one active NetworkManager connection and the device it is on.
type nmConn struct{ Name, UUID, Type, Device string }

// nmIPv4 is the IPv4 side of a connection profile, as nmcli prints it.
type nmIPv4 struct {
	Method        string // auto, manual, link-local, shared, disabled
	Addresses     []string
	Gateway       string
	DNS           []string
	Search        []string
	IgnoreAutoDNS bool
}

// splitTerse splits one line of `nmcli -t` output on unescaped colons.
func splitTerse(line string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case c == ':':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, cur.String())
}

// nmRunning says whether NetworkManager is there to be asked.
func nmRunning(ctx context.Context, e sysEnv) bool {
	if !e.has(nmcli) {
		return false
	}
	out, err := e.run(ctx, nmcli, "-t", "-f", "RUNNING", "general")
	return err == nil && strings.TrimSpace(string(out)) == "running"
}

// nmActive lists the active connections that are on a device.
func nmActive(ctx context.Context, e sysEnv) ([]nmConn, error) {
	out, err := e.run(ctx, nmcli, "-t", "-f", "NAME,UUID,TYPE,DEVICE", "connection", "show", "--active")
	if err != nil {
		return nil, fmt.Errorf("nmcli connection show: %w", err)
	}
	var conns []nmConn
	for _, l := range strings.Split(string(out), "\n") {
		f := splitTerse(strings.TrimRight(l, "\r"))
		if len(f) != 4 || f[1] == "" || f[3] == "" || f[3] == "--" {
			continue
		}
		conns = append(conns, nmConn{Name: f[0], UUID: f[1], Type: f[2], Device: f[3]})
	}
	return conns, nil
}

// nmFor finds the active connection on a device.
func nmFor(ctx context.Context, e sysEnv, dev string) (nmConn, error) {
	conns, err := nmActive(ctx, e)
	if err != nil {
		return nmConn{}, err
	}
	for _, c := range conns {
		if c.Device == dev {
			return c, nil
		}
	}
	return nmConn{}, fmt.Errorf("NetworkManager has no active connection on %s", dev)
}

// nmList splits a list value. nmcli separates addresses with ", " and DNS
// servers with ",", so both, spaces and semicolons are accepted.
func nmList(s string) []string {
	l := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' || r == '|' || r == '\n' })
	if len(l) == 0 {
		return nil
	}
	return l
}

// nmReadIPv4 reads the IPv4 settings of a connection. It reads one value per
// line, in a fixed order, so empty values keep their place.
func nmReadIPv4(ctx context.Context, e sysEnv, uuid string) (nmIPv4, error) {
	out, err := e.run(ctx, nmcli, "-g", "ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.dns-search,ipv4.ignore-auto-dns", "connection", "show", uuid)
	if err != nil {
		return nmIPv4{}, fmt.Errorf("nmcli connection show: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 6 {
		return nmIPv4{}, fmt.Errorf("nmcli printed %d lines where 6 were expected", len(lines))
	}
	v := nmIPv4{
		Method:        strings.TrimSpace(lines[0]),
		Addresses:     nmList(lines[1]),
		Gateway:       strings.TrimSpace(lines[2]),
		DNS:           nmList(lines[3]),
		Search:        nmList(lines[4]),
		IgnoreAutoDNS: strings.TrimSpace(lines[5]) == "yes",
	}
	if v.Method == "" {
		return nmIPv4{}, fmt.Errorf("nmcli did not say how the connection gets its address")
	}
	return v, nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// modifyArgs is the nmcli command that makes a profile hold exactly v.
func (v nmIPv4) modifyArgs(uuid string) []string {
	return []string{nmcli, "connection", "modify", uuid,
		"ipv4.method", v.Method,
		"ipv4.addresses", strings.Join(v.Addresses, ","),
		"ipv4.gateway", v.Gateway,
		"ipv4.dns", strings.Join(v.DNS, ","),
		"ipv4.dns-search", strings.Join(v.Search, ","),
		"ipv4.ignore-auto-dns", yesNo(v.IgnoreAutoDNS)}
}

// nmSet changes a connection and re-applies it to its device. Both undo steps
// are in the journal before the first change, so a crash between the two
// leaves a node that is put back. Undo steps run last first: the old profile
// is restored, then the device is told to use it.
func nmSet(ctx context.Context, s *stepper, c nmConn, old, next nmIPv4) error {
	reapply := []string{nmcli, "device", "reapply", c.Device}
	s.record(reapply)
	s.record(old.modifyArgs(c.UUID))
	if err := s.run(ctx, nil, next.modifyArgs(c.UUID)...); err != nil {
		return err
	}
	return s.run(ctx, nil, reapply...)
}

// nmLive reads the addresses and DNS servers the device really has now.
func nmLive(ctx context.Context, e sysEnv, dev string) (addrs, dns []string, err error) {
	out, err := e.run(ctx, nmcli, "-g", "IP4.ADDRESS,IP4.DNS", "device", "show", dev)
	if err != nil {
		return nil, nil, fmt.Errorf("nmcli device show: %w", err)
	}
	// One value per line is the usual shape, but a list may share a line, so
	// anything that parses as an address is kept and the rest is ignored.
	for _, w := range nmList(string(out)) {
		if strings.Contains(w, "/") {
			addrs = append(addrs, w)
		} else if w != "" {
			dns = append(dns, w)
		}
	}
	return addrs, dns, nil
}

type ctxKey string

// peerKey lets tests say where the controller's calls come from.
const peerKey ctxKey = "peer"

// peerHost is the address the controller called from, empty if unknown.
func peerHost(ctx context.Context) string {
	if h, ok := ctx.Value(peerKey).(string); ok {
		return h
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		h := p.Addr.String()
		if i := strings.LastIndex(h, ":"); i > 0 {
			h = h[:i]
		}
		return strings.Trim(h, "[]")
	}
	return ""
}

// routeDev asks which interface reaches an address (`ip route get`).
func routeDev(ctx context.Context, e sysEnv, host string) string {
	if host == "" || !e.has("ip") {
		return ""
	}
	out, err := e.run(ctx, "ip", "-4", "-o", "route", "get", host)
	if err != nil {
		return ""
	}
	f := strings.Fields(string(out))
	for i, w := range f {
		if w == "dev" && i+1 < len(f) {
			return f[i+1]
		}
	}
	return ""
}

// pathGuard says why an interface is one a change could cut the node off from
// something it needs.
type pathGuard struct {
	Hard []string // the change is refused
	Soft []string // the change needs an acknowledgement, and may not move the address
}

// k3sOwned names the interfaces K3s and its overlay create and own.
func k3sOwned(name string) bool {
	for _, p := range []string{"flannel", "cni", "veth", "cali", "kube-", "docker", "br-", "cilium", "vxlan", "wg-flannel", "tunl"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// k3sConfigIfaces reads the interface K3s was told to use for its overlay,
// and the interface that holds its node address.
func k3sConfigIfaces(ctx context.Context, e sysEnv) (ifaces map[string]bool, nodeIPs []string) {
	ifaces = map[string]bool{}
	files := []string{e.fs.path("/etc/rancher/k3s/config.yaml")}
	if more, err := filepath.Glob(e.fs.path("/etc/rancher/k3s/config.yaml.d/*.yaml")); err == nil {
		files = append(files, more...)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch {
			case ok && k == "flannel-iface" && v != "":
				ifaces[v] = true
			case ok && (k == "node-ip" || k == "advertise-address") && v != "":
				nodeIPs = append(nodeIPs, strings.Split(v, ",")...)
			}
		}
	}
	return ifaces, nodeIPs
}

// ifaceOfAddr finds which interface holds a local address.
func ifaceOfAddr(ctx context.Context, e sysEnv, addr string) string {
	if !e.has("ip") {
		return ""
	}
	out, err := e.run(ctx, "ip", "-4", "-o", "addr", "show")
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		for i, w := range f {
			if w == "inet" && i+1 < len(f) && strings.HasPrefix(f[i+1], strings.TrimSpace(addr)+"/") && len(f) > 1 {
				return strings.TrimSuffix(f[1], ":")
			}
		}
	}
	return ""
}

// netbootHost finds the server a network-booted node gets its root from.
func netbootHost(e sysEnv) string {
	if entries, err := parseMounts(e.fs); err == nil {
		for _, m := range entries {
			if m.target == "/" {
				if h, _, ok := strings.Cut(m.source, ":"); ok && networkFS[m.fstype] {
					return h
				}
			}
		}
	}
	if b, err := os.ReadFile(e.fs.path("/proc/cmdline")); err == nil {
		for _, w := range strings.Fields(string(b)) {
			for _, k := range []string{"netroot=iscsi:", "netroot=nfs:", "nfsroot="} {
				if rest, ok := strings.CutPrefix(w, k); ok {
					rest = strings.TrimPrefix(rest, "@")
					h, _, _ := strings.Cut(rest, ":")
					return strings.TrimSpace(h)
				}
			}
		}
	}
	return ""
}

// lowerDevices lists what an interface is built on: the ports of a bridge or
// bond, a VLAN's parent, and anything the kernel lists as a lower device. It
// follows the chain down, so a VLAN on a bond on two ports names all three.
func lowerDevices(fs netFS, dev string, seen map[string]bool) []string {
	if seen[dev] {
		return nil
	}
	seen[dev] = true
	var low []string
	add := func(n string) {
		if n != "" && !seen[n] {
			low = append(low, n)
		}
	}
	if ents, err := os.ReadDir(fs.path("/sys/class/net/" + dev + "/brif")); err == nil {
		for _, e := range ents {
			add(e.Name())
		}
	}
	if b, err := os.ReadFile(fs.path("/sys/class/net/" + dev + "/bonding/slaves")); err == nil {
		for _, n := range strings.Fields(string(b)) {
			add(n)
		}
	}
	if ents, err := os.ReadDir(fs.path("/sys/class/net/" + dev)); err == nil {
		for _, e := range ents {
			if n, ok := strings.CutPrefix(e.Name(), "lower_"); ok {
				add(n)
			}
		}
	}
	if kind, _, parent := classifyInterface(fs, dev); kind == "vlan" {
		add(parent)
	}
	out := append([]string(nil), low...)
	for _, n := range low {
		out = append(out, lowerDevices(fs, n, seen)...)
	}
	return out
}

// guardFor works out which interfaces matter and why. It only ever adds
// reasons. On a node that boots from the network, the root server is looked up
// and everything the interface carrying it is built on is refused; when the
// server cannot be placed (common with iSCSI and TFTP) every interface is.
func guardFor(ctx context.Context, e sysEnv, dev string) pathGuard {
	var g pathGuard
	_, defDev := parseDefaultRoute(e.fs)
	if defDev == dev {
		g.Soft = append(g.Soft, "it carries this node's default route")
	}
	if routeDev(ctx, e, peerHost(ctx)) == dev {
		g.Soft = append(g.Soft, "the controller reaches this node through it")
	}
	ifaces, nodeIPs := k3sConfigIfaces(ctx, e)
	if ifaces[dev] {
		g.Soft = append(g.Soft, "K3s uses it for the cluster network")
	}
	for _, ip := range nodeIPs {
		if ifaceOfAddr(ctx, e, ip) == dev {
			g.Soft = append(g.Soft, "it holds this node's cluster address "+strings.TrimSpace(ip))
			break
		}
	}
	if k3sOwned(dev) {
		g.Hard = append(g.Hard, "it is created and managed by the cluster network")
	}
	if netboot, _ := detectNetboot(e.fs); netboot {
		root := ""
		if host := netbootHost(e); host != "" {
			root = routeDev(ctx, e, host)
		}
		switch {
		case root == "":
			g.Hard = append(g.Hard, "this node boots from the network and the interface its root disk comes through cannot be told, so none is changed")
		case root == dev:
			g.Hard = append(g.Hard, "this node gets its root disk over it")
		default:
			for _, low := range lowerDevices(e.fs, root, map[string]bool{}) {
				if low == dev {
					g.Hard = append(g.Hard, "this node gets its root disk over "+root+", which is built on it")
					break
				}
			}
		}
	}
	return g
}
