package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	networkctl     = "networkctl"
	networkdDir    = "/etc/systemd/network"
	networkdOurDrp = "90-pi-controller.conf"
)

var reNetworkFile = regexp.MustCompile(`(?m)^\s*Network File:\s*(\S+)`)

// networkdInUse says whether systemd-networkd is running and can be asked about an interface.
func networkdInUse(ctx context.Context, e sysEnv) bool {
	if !e.has(networkctl) || !e.has(systemctl) {
		return false
	}
	out, _ := e.run(ctx, systemctl, "is-active", "systemd-networkd")
	return strings.TrimSpace(string(out)) == "active"
}

// ndSettings is what a networkd .network file and its drop-ins say, in the order networkd reads them.
type ndSettings struct {
	dhcp      string // the last DHCP= value, as written
	addresses []string
	gateways  []string
	problem   string
}

// parseNetworkd folds one file's [Network] keys into st. An empty Address= or Gateway= clears the list, as in
// networkd. A [Address] or [Route] section cannot be overridden by a drop-in, so it is a problem.
func parseNetworkd(st *ndSettings, name, text string) {
	section := ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		if l[0] == '[' {
			section = strings.Trim(l, "[]")
			if (section == "Address" || section == "Route") && st.problem == "" {
				st.problem = name + " has a [" + section + "] section, which a drop-in cannot override; change it there"
			}
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok || section != "Network" {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "VLAN", "Bridge", "Bond", "MACVLAN", "MACVTAP", "IPVLAN", "IPVTAP", "VXLAN", "VRF", "Tunnel":
			if st.problem == "" {
				st.problem = name + " has " + k + "=, so a VLAN, bridge, bond or tunnel is built on this interface or it belongs to one; change it there"
			}
		case "DHCP":
			st.dhcp = strings.ToLower(v)
		case "Address":
			if v == "" {
				st.addresses = nil
			} else {
				st.addresses = append(st.addresses, v)
			}
		case "Gateway":
			if v == "" {
				st.gateways = nil
			} else {
				st.gateways = append(st.gateways, v)
			}
		}
	}
}

func dhcpV4(v string) bool { return v == "yes" || v == "true" || v == "on" || v == "1" || v == "ipv4" }
func dhcpV6(v string) bool { return v == "yes" || v == "true" || v == "on" || v == "1" || v == "ipv6" }

type networkdBackend struct{}

func (networkdBackend) name() string { return "systemd-networkd" }

// file asks networkd which .network file it applies to an interface.
func (networkdBackend) file(ctx context.Context, e sysEnv, dev string) (string, string) {
	out, err := e.run(ctx, networkctl, "status", "--no-pager", dev)
	if err != nil {
		return "", "networkctl could not say how " + dev + " is set up: " + firstLine(string(out), err)
	}
	m := reNetworkFile.FindStringSubmatch(string(out))
	if m == nil || m[1] == "n/a" {
		return "", "systemd-networkd has no .network file for " + dev + ", so it is not set up by networkd"
	}
	if strings.HasPrefix(m[1], "/run/") {
		return "", dev + " is set up by a generated file (" + m[1] + "); change what generates it"
	}
	return m[1], ""
}

// read folds the base file and its drop-ins, ours included or not, into the settings networkd will use.
func (b networkdBackend) read(e sysEnv, file string, withOurs bool) (ndSettings, error) {
	var st ndSettings
	body, err := os.ReadFile(e.fs.path(file))
	if err != nil {
		return st, fmt.Errorf("%s could not be read: %w", file, err)
	}
	parseNetworkd(&st, filepath.Base(file), string(body))
	dir := e.fs.path(networkdDir + "/" + filepath.Base(file) + ".d")
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, en := range ents {
		if strings.HasSuffix(en.Name(), ".conf") && (withOurs || en.Name() != networkdOurDrp) {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return st, fmt.Errorf("%s could not be read: %w", n, err)
		}
		if n > networkdOurDrp {
			var later ndSettings
			parseNetworkd(&later, n, string(b))
			if (later.dhcp != "" || later.addresses != nil || later.gateways != nil) && st.problem == "" {
				st.problem = n + " is read after the file this page writes and sets the address or DHCP, so it would override the change"
			}
		}
		parseNetworkd(&st, n, string(b))
	}
	return st, nil
}

func ourDropIn(file string) string {
	return networkdDir + "/" + filepath.Base(file) + ".d/" + networkdOurDrp
}

func ndToIPv4(st ndSettings) nmIPv4 {
	if dhcpV4(st.dhcp) {
		return nmIPv4{Method: "auto"}
	}
	v := nmIPv4{Method: "manual", Addresses: st.addresses}
	if len(st.gateways) > 0 {
		v.Gateway = st.gateways[0]
	}
	return v
}

func (b networkdBackend) target(ctx context.Context, e sysEnv, dev string) (nmIPv4, string) {
	file, why := b.file(ctx, e, dev)
	if why != "" {
		return nmIPv4{}, why
	}
	if msg := ourFileProblem(e, ourDropIn(file)); msg != "" {
		return nmIPv4{}, msg
	}
	others, err := b.read(e, file, false)
	if err != nil {
		return nmIPv4{}, err.Error() + ", so nothing is changed blind"
	}
	if others.problem != "" {
		return nmIPv4{}, others.problem
	}
	// Measured on a real systemd-networkd 255: an empty Address= or Gateway= in a drop-in does not clear what the
	// file above it lists, so a fixed address or gateway set elsewhere cannot be changed by a drop-in.
	if len(others.addresses) > 0 || len(others.gateways) > 0 {
		return nmIPv4{}, dev + " has a fixed address or gateway in " + filepath.Base(file) + " (or its drop-ins), which a drop-in cannot take away; change it there"
	}
	st, err := b.read(e, file, true)
	if err != nil {
		return nmIPv4{}, err.Error() + ", so nothing is changed blind"
	}
	return ndToIPv4(st), ""
}

func (b networkdBackend) set(ctx context.Context, e sysEnv, s *stepper, dev string, cur, next nmIPv4) error {
	file, why := b.file(ctx, e, dev)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	if msg := ourFileProblem(e, ourDropIn(file)); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	st, err := b.read(e, file, false)
	if err != nil {
		return err
	}
	var sb strings.Builder
	sb.WriteString(netplanMarker + " Delete this file to go back to the other settings.\n[Network]\n")
	if next.Method == "auto" {
		// Keep DHCP for IPv6 if the node had it.
		v := "ipv4"
		if dhcpV6(st.dhcp) {
			v = "yes"
		}
		sb.WriteString("DHCP=" + v + "\n")
	} else {
		v := "no"
		if dhcpV6(st.dhcp) {
			v = "ipv6"
		}
		sb.WriteString("DHCP=" + v + "\n")
		for _, a := range next.Addresses {
			if p, err := netip.ParsePrefix(a); err != nil || !p.Addr().Is4() {
				return fmt.Errorf("%q is not an IPv4 address with its prefix", a)
			}
			sb.WriteString("Address=" + a + "\n")
		}
		if next.Gateway != "" {
			sb.WriteString("Gateway=" + next.Gateway + "\n")
		}
	}
	// Undo steps run last first: the drop-in is put back (or removed), networkd reads its files again, and the
	// interface is configured again from them.
	s.record([]string{networkctl, "reconfigure", dev})
	s.record([]string{networkctl, "reload"})
	if err := s.writeFile(ourDropIn(file), []byte(sb.String()), 0o644); err != nil {
		return err
	}
	if err := s.run(ctx, nil, networkctl, "reload"); err != nil {
		return err
	}
	return s.run(ctx, nil, networkctl, "reconfigure", dev)
}

func (b networkdBackend) saved(ctx context.Context, e sysEnv, dev string) (nmIPv4, error) {
	file, why := b.file(ctx, e, dev)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	st, err := b.read(e, file, true)
	if err != nil {
		return nmIPv4{}, err
	}
	return ndToIPv4(st), nil
}

func (networkdBackend) live(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	return ipLive(ctx, e, dev)
}

func (networkdBackend) steps(dev string) []string {
	return []string{
		"write a drop-in beside the .network file of " + dev + " (the file itself is not edited)",
		"networkctl reload, then networkctl reconfigure " + dev,
		"check the node still has the address, and that the controller can reach it to confirm",
	}
}
