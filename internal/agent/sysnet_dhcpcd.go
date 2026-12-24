package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path"
	"strings"
)

const dhcpcdFile = "/etc/dhcpcd.conf"

// dhcpcd keeps an interface's settings in a block of the person's own /etc/dhcpcd.conf: an `interface <name>` line
// and the options under it. As with ifupdown there is no second file that overrides it, so this backend edits that
// one block in place: the whole file is saved first (a roll back puts it back byte for byte), only the address and
// router lines of that interface's block change, and comments, order and every other option stay. Anything it
// cannot read with certainty is refused. dhcpcd's own rebind (`dhcpcd -n <dev>`) re-reads the file and moves only
// that interface, so the other interfaces and the daemon are not restarted.

func dhcpcdInUse(ctx context.Context, e sysEnv) bool {
	if !e.has("dhcpcd") || !pathExists(e.fs.path(dhcpcdFile)) {
		return false
	}
	out, err := e.run(ctx, "systemctl", "is-active", "dhcpcd")
	return err == nil && strings.TrimSpace(string(out)) == "active"
}

// dhcpcdKnown are the options inside an interface block that this backend understands and leaves alone (other
// than the two it owns). Anything else (hooks, fallback profiles, inform, ARP and DUID settings) could do things
// that a change here would not account for, so the block is refused.
var dhcpcdKnown = map[string]bool{
	"metric": true, "noipv6": true, "noipv6rs": true, "noipv4ll": true, "ipv4only": true,
}

// dhcpcdStatic are the `static` options understood; ip_address and routers are the ones a change rewrites.
var dhcpcdStatic = map[string]bool{
	"ip_address": true, "routers": true, "domain_name_servers": true, "domain_search": true,
	"domain_name": true, "ip6_address": true,
}

var dhcpcdOwned = map[string]bool{"ip_address": true, "routers": true}

type dhcpcdBlock struct {
	lines      []string
	start, end int // lines [start, end): the interface line and its options; start is -1 when there is no block
}

func dhcpcdWord(line string) (string, []string) {
	f := strings.Fields(line)
	if len(f) == 0 || strings.HasPrefix(f[0], "#") {
		return "", nil
	}
	return strings.ToLower(f[0]), f[1:]
}

func dhcpcdStarts(k string) bool {
	return k == "interface" || k == "ssid" || k == "profile" || k == "arping"
}

// dhcpcdStaticKey returns the name after `static` and its value, when the line is a `static name=value` line.
func dhcpcdStaticKey(line string) (key, val string, ok bool) {
	k, rest := dhcpcdWord(line)
	if k != "static" || len(rest) == 0 {
		return "", "", false
	}
	j := strings.Join(rest, " ")
	name, v, found := strings.Cut(j, "=")
	if !found {
		return strings.ToLower(strings.TrimSpace(name)), "", true
	}
	return strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(v), true
}

// dhcpcdFind reads the file and finds the one block for dev, or says why the interface is not changed.
func dhcpcdFind(e sysEnv, dev string) (*dhcpcdBlock, string) {
	fi, err := os.Lstat(e.fs.path(dhcpcdFile))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return nil, dhcpcdFile + " is a link or cannot be read, so it is not edited"
	}
	b, err := os.ReadFile(e.fs.path(dhcpcdFile))
	if err != nil {
		return nil, dhcpcdFile + " could not be read (" + err.Error() + "), so nothing is changed blind"
	}
	lines := strings.Split(string(b), "\n")
	blk := &dhcpcdBlock{lines: lines, start: -1}
	var allow, deny []string
	section := "" // "" while in the global part
	for i, l := range lines {
		k, rest := dhcpcdWord(l)
		if k == "" {
			continue
		}
		if dhcpcdStarts(k) {
			section = k
			if len(rest) == 0 {
				return nil, fmt.Sprintf("%s line %d has %s with no name", dhcpcdFile, i+1, k)
			}
			if k == "interface" {
				name := rest[0]
				if name == dev {
					if blk.start >= 0 {
						return nil, dev + " has more than one `interface " + dev + "` block in " + dhcpcdFile + ", so which one applies is not changed from here"
					}
					blk.start, blk.end = i, i+1
					continue
				}
				if ok, _ := path.Match(name, dev); ok {
					return nil, "the block `interface " + name + "` in " + dhcpcdFile + " also applies to " + dev + ", so it is not changed from here"
				}
			}
			continue
		}
		if section == "" {
			switch k {
			case "allowinterfaces":
				allow = append(allow, rest...)
			case "denyinterfaces":
				deny = append(deny, rest...)
			case "static":
				return nil, dhcpcdFile + " sets a `static` option for every interface, so " + dev + " is not changed from here"
			}
			continue
		}
	}
	// Second pass: the extent of dev's block and what is inside it.
	if blk.start >= 0 {
		for j := blk.start + 1; j < len(lines); j++ {
			k, _ := dhcpcdWord(lines[j])
			if dhcpcdStarts(k) {
				break
			}
			if k != "" {
				blk.end = j + 1
			}
		}
		for _, l := range lines[blk.start+1 : blk.end] {
			k, _ := dhcpcdWord(l)
			if k == "" {
				continue
			}
			if k == "static" {
				name, _, ok := dhcpcdStaticKey(l)
				if !ok || !dhcpcdStatic[name] {
					return nil, "the block has the option `" + strings.TrimSpace(l) + "`, which is not understood here, so it is not changed"
				}
				continue
			}
			if !dhcpcdKnown[k] {
				return nil, "the block has the option " + k + ", which is not understood here, so it is not changed"
			}
		}
	}
	for _, p := range deny {
		if ok, _ := path.Match(p, dev); ok {
			return nil, "dhcpcd is told to leave " + dev + " alone (denyinterfaces " + p + "), so it is not changed from here"
		}
	}
	if len(allow) > 0 {
		found := false
		for _, p := range allow {
			if ok, _ := path.Match(p, dev); ok {
				found = true
			}
		}
		if !found {
			return nil, "dhcpcd is set to manage only " + strings.Join(allow, ", ") + ", not " + dev + ", so it is not changed from here"
		}
	}
	return blk, ""
}

// dhcpcdSettings reads a block into the shape the other backends use.
func dhcpcdSettings(blk *dhcpcdBlock) (nmIPv4, string) {
	v := nmIPv4{Method: "auto"}
	if blk.start < 0 {
		return v, ""
	}
	var addr string
	for _, l := range blk.lines[blk.start+1 : blk.end] {
		name, val, ok := dhcpcdStaticKey(l)
		if !ok {
			continue
		}
		switch name {
		case "ip_address":
			if addr != "" {
				return v, "the block has more than one ip_address line, which is not changed from here"
			}
			addr = val
		case "routers":
			if val != "" && strings.ContainsAny(val, " \t") {
				return v, "the block has more than one router, which is not changed from here"
			}
			v.Gateway = val
		}
	}
	if addr == "" {
		v.Gateway = ""
		return v, ""
	}
	p, err := netip.ParsePrefix(addr)
	if err != nil || !p.Addr().Is4() {
		return v, "the address " + addr + " is not an IPv4 address with a prefix (such as 192.168.1.5/24), so it is not changed from here"
	}
	v.Method = "manual"
	v.Addresses = []string{p.String()}
	return v, ""
}

// render returns the file's lines with the block changed to next.
func (blk *dhcpcdBlock) render(next nmIPv4, dev string) ([]string, error) {
	var added []string
	indent := ""
	if next.Method == "manual" {
		if len(next.Addresses) != 1 {
			return nil, fmt.Errorf("a fixed address needs exactly one address")
		}
		p, err := netip.ParsePrefix(next.Addresses[0])
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("%q is not an IPv4 address with its prefix", next.Addresses[0])
		}
		added = append(added, "static ip_address="+p.String())
		if next.Gateway != "" {
			added = append(added, "static routers="+next.Gateway)
		}
	}
	if blk.start < 0 {
		out := append([]string(nil), blk.lines...)
		for len(out) > 0 && out[len(out)-1] == "" {
			out = out[:len(out)-1]
		}
		out = append(out, "", "interface "+dev)
		out = append(out, added...)
		return append(out, ""), nil
	}
	var body []string
	for _, l := range blk.lines[blk.start+1 : blk.end] {
		if k, _ := dhcpcdWord(l); k != "" && indent == "" {
			indent = l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		}
		if name, _, ok := dhcpcdStaticKey(l); ok && dhcpcdOwned[name] {
			continue
		}
		body = append(body, l)
	}
	out := append([]string(nil), blk.lines[:blk.start+1]...)
	for _, a := range added {
		out = append(out, indent+a)
	}
	out = append(out, body...)
	return append(out, blk.lines[blk.end:]...), nil
}

type dhcpcdBackend struct{}

func (dhcpcdBackend) name() string { return "dhcpcd" }

func (dhcpcdBackend) lookup(e sysEnv, dev string) (*dhcpcdBlock, string) {
	// Rebinding the interface that carries a network-booted node's root disk could cut the disk off, so such a node
	// gets no dhcpcd change at all until that is proven safe.
	if netboot, w := detectNetboot(e.fs); netboot {
		return nil, "this node boots from the network (" + w + "), so no dhcpcd change is made here until that is proven safe on a network-booted node"
	}
	return dhcpcdFind(e, dev)
}

// guard is what a new change must pass beyond reading the block.
func (dhcpcdBackend) guard(e sysEnv, dev string) string {
	// ifupdown also holding settings for the interface means two tools fight over it.
	if e.has("ifup") && pathExists(e.fs.path(ifaceFile)) {
		files, err := readIfFiles(e)
		if err != nil {
			return "ifupdown's files could not be read with certainty (" + err.Error() + "), so it is not known whether ifupdown also sets up " + dev
		}
		if _, why := findStanza(files, dev); why == "" || strings.Contains(why, "stanzas") {
			return dev + " is also set up by ifupdown in /etc/network/interfaces, so which tool applies is not changed from here"
		}
	}
	return ""
}

func (b dhcpcdBackend) target(_ context.Context, e sysEnv, dev string) (nmIPv4, string) {
	if w := b.guard(e, dev); w != "" {
		return nmIPv4{}, w
	}
	blk, why := b.lookup(e, dev)
	if why != "" {
		return nmIPv4{}, why
	}
	return dhcpcdSettings(blk)
}

func (b dhcpcdBackend) set(ctx context.Context, e sysEnv, s *stepper, dev string, _, next nmIPv4) error {
	if w := b.guard(e, dev); w != "" {
		return fmt.Errorf("%s", w)
	}
	blk, why := b.lookup(e, dev)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	if _, why := dhcpcdSettings(blk); why != "" {
		return fmt.Errorf("%s", why)
	}
	lines, err := blk.render(next, dev)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(e.fs.path(dhcpcdFile)); err == nil {
		mode = fi.Mode().Perm()
	}
	// Undo steps run last first: put the file back, then have dhcpcd read it again and rebind the interface.
	s.record([]string{"dhcpcd", "-n", dev})
	if err := s.writeFile(dhcpcdFile, []byte(strings.Join(lines, "\n")), mode); err != nil {
		return err
	}
	return s.run(ctx, nil, "dhcpcd", "-n", dev)
}

func (b dhcpcdBackend) saved(_ context.Context, e sysEnv, dev string) (nmIPv4, error) {
	blk, why := b.lookup(e, dev)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	v, why := dhcpcdSettings(blk)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	return v, nil
}

func (dhcpcdBackend) live(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	return ipLive(ctx, e, dev)
}

func (dhcpcdBackend) steps(dev string) []string {
	return []string{
		"save /etc/dhcpcd.conf so it can be put back exactly",
		"change only the address and router lines of the `interface " + dev + "` block (comments and other options stay)",
		"dhcpcd -n " + dev + ": dhcpcd reads the file again and moves only that interface (it checks the address with ARP first, which takes a few seconds)",
		"check the node still has the address, and that the controller can reach it to confirm",
	}
}
