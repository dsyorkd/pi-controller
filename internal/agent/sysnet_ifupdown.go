package agent

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const ifaceFile = "/etc/network/interfaces"

// ifupdown keeps an interface's settings in a stanza of the person's own /etc/network/interfaces (or a file it
// sources). There is no way to add a second file that overrides it, so this backend edits that one stanza in
// place: the whole file is saved first (a roll back puts it back byte for byte), only the lines of that
// interface's stanza change, and comments and order are kept. Anything it cannot read with certainty is refused.

func ifupdownInUse(ctx context.Context, e sysEnv) bool {
	return e.has("ifup") && e.has("ifdown") && pathExists(e.fs.path(ifaceFile))
}

// ifOptions are the stanza options this backend understands. Anything else (hooks, bridge and bond options,
// wireless settings) could do things that a change here would not account for, so the stanza is refused.
var ifOptions = map[string]bool{
	"address": true, "netmask": true, "gateway": true, "broadcast": true, "network": true,
	"dns-nameservers": true, "dns-nameserver": true, "dns-search": true, "dns-domain": true,
	"mtu": true, "hwaddress": true, "metric": true, "hostname": true, "client": true,
}

// ifAddressKeys are the options a change rewrites; they are removed and written again.
var ifAddressKeys = map[string]bool{"address": true, "netmask": true, "gateway": true, "broadcast": true, "network": true}

type ifFile struct {
	path  string
	lines []string
}

type ifStanza struct {
	file       *ifFile
	start, end int // lines [start, end): the iface line and its options
	method     string
}

func ifKeyword(line string) string {
	f := strings.Fields(line)
	if len(f) == 0 || strings.HasPrefix(f[0], "#") {
		return ""
	}
	return strings.ToLower(f[0])
}

func isStanzaKeyword(k string) bool {
	return k == "iface" || k == "auto" || k == "mapping" || k == "source" || k == "source-directory" || k == "source-line" ||
		k == "no-auto-down" || k == "no-scripts" || strings.HasPrefix(k, "allow-")
}

// ifGlob expands one source pattern: absolute, or relative to /etc/network, and kept under /etc.
func ifGlob(e sysEnv, pattern string) ([]string, error) {
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join("/etc/network", pattern)
	}
	pattern = filepath.Clean(pattern)
	if !strings.HasPrefix(pattern, "/etc/") {
		return nil, fmt.Errorf("it sources %s, which is outside /etc", pattern)
	}
	m, err := filepath.Glob(e.fs.path(pattern))
	if err != nil {
		return nil, fmt.Errorf("it sources %s, which is not a valid pattern", pattern)
	}
	sort.Strings(m)
	var out []string
	for _, f := range m {
		out = append(out, strings.TrimPrefix(f, e.fs.root))
	}
	return out, nil
}

// readIfFiles reads /etc/network/interfaces and the files it sources.
func readIfFiles(e sysEnv) ([]*ifFile, error) {
	var out []*ifFile
	seen := map[string]bool{}
	var walk func(p string, depth int) error
	walk = func(p string, depth int) error {
		if seen[p] {
			return nil
		}
		seen[p] = true
		if depth > 4 {
			return fmt.Errorf("the source lines nest too deeply")
		}
		b, err := os.ReadFile(e.fs.path(p))
		if err != nil {
			return fmt.Errorf("%s could not be read: %w", p, err)
		}
		f := &ifFile{path: p, lines: strings.Split(string(b), "\n")}
		out = append(out, f)
		for i, l := range f.lines {
			if strings.HasSuffix(strings.TrimRight(l, " \t\r"), "\\") {
				return fmt.Errorf("%s line %d continues on the next line, which is not read here", p, i+1)
			}
			switch k := ifKeyword(l); k {
			case "mapping":
				return fmt.Errorf("%s has a mapping stanza, which is not read here", p)
			case "source", "source-directory":
				fl := strings.Fields(l)
				if len(fl) != 2 {
					return fmt.Errorf("%s line %d: %s needs exactly one path", p, i+1, k)
				}
				pat := fl[1]
				if k == "source-directory" {
					pat = strings.TrimRight(pat, "/") + "/*"
				}
				files, err := ifGlob(e, pat)
				if err != nil {
					return err
				}
				for _, sf := range files {
					fi, err := os.Lstat(e.fs.path(sf))
					if err != nil || !fi.Mode().IsRegular() {
						continue
					}
					if k == "source-directory" && strings.ContainsAny(filepath.Base(sf), ".~") {
						continue // ifupdown ignores names that are not plain words in a source-directory
					}
					if err := walk(sf, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := walk(ifaceFile, 0); err != nil {
		return nil, err
	}
	return out, nil
}

// findStanza finds the one `iface <dev> inet ...` stanza.
func findStanza(files []*ifFile, dev string) (*ifStanza, string) {
	var found []*ifStanza
	for _, f := range files {
		for i, l := range f.lines {
			fl := strings.Fields(l)
			if len(fl) >= 3 && strings.ToLower(fl[0]) == "iface" && fl[1] == dev && strings.ToLower(fl[2]) == "inet" {
				st := &ifStanza{file: f, start: i, end: i + 1}
				if len(fl) >= 4 {
					st.method = strings.ToLower(fl[3])
				}
				for j := i + 1; j < len(f.lines); j++ {
					k := ifKeyword(f.lines[j])
					if isStanzaKeyword(k) {
						break
					}
					if k != "" {
						st.end = j + 1
					}
				}
				found = append(found, st)
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, dev + " has no `iface " + dev + " inet` stanza in /etc/network/interfaces or the files it sources, so it is not set up by ifupdown"
	case 1:
		return found[0], ""
	}
	return nil, dev + " has " + fmt.Sprint(len(found)) + " `iface " + dev + " inet` stanzas, so which one applies is not changed from here"
}

// ifSettings reads a stanza into the same shape the other backends use, or says why it is not understood.
func ifSettings(st *ifStanza) (nmIPv4, string) {
	var v nmIPv4
	var addr, mask string
	for _, l := range st.file.lines[st.start+1 : st.end] {
		k := ifKeyword(l)
		if k == "" {
			continue
		}
		if !ifOptions[k] {
			return v, "the stanza has the option " + k + ", which is not understood here, so it is not changed"
		}
		f := strings.Fields(l)
		if len(f) < 2 {
			return v, "the stanza has an empty " + k + " line"
		}
		switch k {
		case "address":
			if addr != "" {
				return v, "the stanza has more than one address, which is not changed from here"
			}
			addr = f[1]
		case "netmask":
			mask = f[1]
		case "gateway":
			v.Gateway = f[1]
		}
	}
	switch st.method {
	case "dhcp":
		v.Method = "auto"
		v.Gateway = ""
	case "static":
		v.Method = "manual"
		if addr != "" {
			p, err := ifPrefix(addr, mask)
			if err != nil {
				return v, err.Error()
			}
			v.Addresses = []string{p}
		}
	default:
		return v, "the interface uses the method \"" + st.method + "\", which is not changed from here"
	}
	return v, ""
}

// ifPrefix turns an address and an optional netmask (or a /prefix) into address/prefix.
func ifPrefix(addr, mask string) (string, error) {
	if strings.Contains(addr, "/") {
		p, err := netip.ParsePrefix(addr)
		if err != nil || !p.Addr().Is4() {
			return "", fmt.Errorf("the address %q is not an IPv4 address with a prefix", addr)
		}
		return p.String(), nil
	}
	a, err := netip.ParseAddr(addr)
	if err != nil || !a.Is4() {
		return "", fmt.Errorf("the address %q is not an IPv4 address", addr)
	}
	m := net.ParseIP(mask)
	if m == nil || m.To4() == nil {
		return "", fmt.Errorf("the address %s has no usable netmask", addr)
	}
	ones, bits := net.IPMask(m.To4()).Size()
	if bits != 32 {
		return "", fmt.Errorf("the netmask %s is not a plain netmask", mask)
	}
	return fmt.Sprintf("%s/%d", a, ones), nil
}

// render returns the file's lines with the stanza changed to next.
func (st *ifStanza) render(next nmIPv4, dev string) ([]string, error) {
	indent := "    "
	var body []string
	for _, l := range st.file.lines[st.start+1 : st.end] {
		if k := ifKeyword(l); k != "" && ifAddressKeys[k] {
			continue
		}
		if k := ifKeyword(l); k != "" && indent == "    " {
			indent = l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		}
		body = append(body, l)
	}
	orig := st.file.lines[st.start]
	lead := orig[:len(orig)-len(strings.TrimLeft(orig, " \t"))]
	head := lead + fmt.Sprintf("iface %s inet dhcp", dev)
	var added []string
	if next.Method == "manual" {
		head = lead + fmt.Sprintf("iface %s inet static", dev)
		if len(next.Addresses) != 1 {
			return nil, fmt.Errorf("a fixed address needs exactly one address")
		}
		p, err := netip.ParsePrefix(next.Addresses[0])
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("%q is not an IPv4 address with its prefix", next.Addresses[0])
		}
		mask := net.IP(net.CIDRMask(p.Bits(), 32)).String()
		added = append(added, indent+"address "+p.Addr().String(), indent+"netmask "+mask)
		if next.Gateway != "" {
			added = append(added, indent+"gateway "+next.Gateway)
		}
	}
	out := append([]string(nil), st.file.lines[:st.start]...)
	out = append(out, head)
	out = append(out, added...)
	out = append(out, body...)
	return append(out, st.file.lines[st.end:]...), nil
}

type ifupdownBackend struct{}

// ifupdown2 installs the same ifup and ifdown but works differently (its own state, ifreload), and was never
// run here, so a node that has it gets no change. A version that cannot be read is refused as well.
func ifupdown2Problem(ctx context.Context, e sysEnv) string {
	if e.has("ifreload") {
		return "this node has ifupdown2 (ifreload is installed), which works differently from ifupdown and was not tried here, so no change is made"
	}
	out, err := e.run(ctx, "ifup", "--version")
	v := strings.TrimSpace(string(out))
	if err != nil && v == "" {
		return "the version of ifup could not be read, so it is not known whether this is ifupdown or ifupdown2, and no change is made"
	}
	if v == "" {
		return "ifup --version printed nothing, so it is not known whether this is ifupdown or ifupdown2, and no change is made"
	}
	if strings.Contains(strings.ToLower(v), "ifupdown2") {
		return "this node has ifupdown2, which works differently from ifupdown and was not tried here, so no change is made"
	}
	return ""
}

var ifStackKeys = map[string]bool{
	"bridge_ports": true, "bridge-ports": true, "bond-slaves": true, "bond_slaves": true,
	"vlan-raw-device": true, "vlan_raw_device": true, "bond-primary": true, "bond_primary": true,
}

// ifStackedInFiles finds another stanza that names dev as a bridge port, bond slave or VLAN device, or is a
// VLAN named <dev>.<id>.
func ifStackedInFiles(files []*ifFile, dev string) string {
	for _, f := range files {
		for _, l := range f.lines {
			fl := strings.Fields(l)
			if len(fl) >= 2 && strings.ToLower(fl[0]) == "iface" {
				if id, ok := strings.CutPrefix(fl[1], dev+"."); ok {
					if _, err := strconv.Atoi(id); err == nil {
						return fl[1] + " (a VLAN) is built on " + dev + " in " + f.path
					}
				}
			}
			if len(fl) >= 2 && ifStackKeys[ifKeyword(l)] {
				for _, w := range fl[1:] {
					if w == dev {
						return dev + " is named by " + fl[0] + " in " + f.path + ", so a bridge, bond or VLAN is built on it"
					}
				}
			}
		}
	}
	return ""
}

func (ifupdownBackend) name() string { return "ifupdown" }

func (ifupdownBackend) lookup(e sysEnv, dev string) (*ifStanza, string) {
	// ifdown and ifup of one interface can still disturb the one that carries a network-booted node's root disk
	// (a bridge, bond or VLAN on it, or the scripts around it), so such a node gets no ifupdown change at all.
	if netboot, w := detectNetboot(e.fs); netboot {
		return nil, "this node boots from the network (" + w + "), so no ifupdown change is made here until that is proven safe on a network-booted node"
	}
	files, err := readIfFiles(e)
	if err != nil {
		return nil, "ifupdown's files could not be read with certainty (" + err.Error() + "), so nothing is changed blind"
	}
	st, why := findStanza(files, dev)
	if why != "" {
		return nil, why
	}
	if fi, err := os.Lstat(e.fs.path(st.file.path)); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return nil, st.file.path + " is a link, so it is not edited"
	}
	return st, ""
}

// guard is what a new change must pass beyond reading the stanza; reading back and undoing skip it.
func (ifupdownBackend) guard(ctx context.Context, e sysEnv, dev string) string {
	if w := ifupdown2Problem(ctx, e); w != "" {
		return w
	}
	if files, err := readIfFiles(e); err == nil {
		if w := ifStackedInFiles(files, dev); w != "" {
			return w + ", so it is not changed from here"
		}
	}
	return ""
}

func (b ifupdownBackend) target(ctx context.Context, e sysEnv, dev string) (nmIPv4, string) {
	if w := b.guard(ctx, e, dev); w != "" {
		return nmIPv4{}, w
	}
	st, why := b.lookup(e, dev)
	if why != "" {
		return nmIPv4{}, why
	}
	return ifSettings(st)
}

func (b ifupdownBackend) set(ctx context.Context, e sysEnv, s *stepper, dev string, _, next nmIPv4) error {
	if w := b.guard(ctx, e, dev); w != "" {
		return fmt.Errorf("%s", w)
	}
	st, why := b.lookup(e, dev)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	if _, why := ifSettings(st); why != "" {
		return fmt.Errorf("%s", why)
	}
	lines, err := st.render(next, dev)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(st.file.path)); err == nil {
		mode = fi.Mode().Perm()
	}
	// The interface is taken down with the settings it was brought up with, the file is changed, and it is brought
	// up with the new ones. Undo steps run last first: take it down as it is now, put the file back, bring it up.
	s.record([]string{"ifup", dev})
	if err := s.run(ctx, nil, "ifdown", dev); err != nil {
		return err
	}
	if err := s.writeFile(st.file.path, []byte(strings.Join(lines, "\n")), mode); err != nil {
		return err
	}
	s.record([]string{"ifdown", "--force", dev})
	return s.run(ctx, nil, "ifup", dev)
}

func (b ifupdownBackend) saved(_ context.Context, e sysEnv, dev string) (nmIPv4, error) {
	st, why := b.lookup(e, dev)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	v, why := ifSettings(st)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	return v, nil
}

func (ifupdownBackend) live(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	return ipLive(ctx, e, dev)
}

func (ifupdownBackend) steps(dev string) []string {
	return []string{
		"save /etc/network/interfaces (or the file the stanza is in) so it can be put back exactly",
		"ifdown " + dev + " with the settings it has now",
		"change only the stanza of " + dev + " (comments and other lines stay)",
		"ifup " + dev + ", then check the node still has the address and that the controller can reach it to confirm",
	}
}
