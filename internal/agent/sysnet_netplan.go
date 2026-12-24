package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	netplanBin    = "netplan"
	netplanMarker = "# Written by Pi Controller."
)

// netplanDirs are where netplan reads its files; a file with the same name in /etc wins over the others.
var netplanDirs = []string{"/lib/netplan", "/etc/netplan", "/run/netplan"}

func netplanInUse(e sysEnv) bool {
	if !e.has(netplanBin) {
		return false
	}
	for _, d := range netplanDirs {
		if m, _ := filepath.Glob(e.fs.path(d + "/*.yaml")); len(m) > 0 {
			return true
		}
	}
	return false
}

// netplanOurFile is the one file this page writes for an interface. It is named so that it is read after the
// usual files (netplan reads them by name, and a later file overrides an earlier one).
func netplanOurFile(dev string) string { return "/etc/netplan/99-pi-controller-" + dev + ".yaml" }

type netplanFile struct {
	path string // as the node knows it
	name string
	net  map[string]any
}

// readNetplan reads every netplan file in the order netplan does. A file that cannot be read or parsed is an
// error: a guess about what the other files say could break the node's network.
func readNetplan(e sysEnv) ([]netplanFile, error) {
	byName := map[string]string{}
	for _, d := range netplanDirs {
		m, _ := filepath.Glob(e.fs.path(d + "/*.yaml"))
		for _, f := range m {
			byName[filepath.Base(f)] = f
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []netplanFile
	for _, n := range names {
		b, err := os.ReadFile(byName[n])
		if err != nil {
			return nil, fmt.Errorf("%s could not be read: %w", n, err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("%s could not be parsed: %w", n, err)
		}
		net, _ := doc["network"].(map[string]any)
		out = append(out, netplanFile{path: strings.TrimPrefix(byName[n], e.fs.root), name: n, net: net})
	}
	return out, nil
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asList(v any) []any { l, _ := v.([]any); return l }

// netplanIDs finds the netplan definitions that stand for an interface: the id is its name, or it matches or
// renames to it.
func netplanIDs(files []netplanFile, dev string) []string {
	seen := map[string]bool{}
	var ids []string
	for _, f := range files {
		for id, v := range asMap(f.net["ethernets"]) {
			d := asMap(v)
			if id == dev && d["match"] == nil && d["set-name"] == nil || asMap(d["match"])["name"] == dev || d["set-name"] == dev {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// netplanState is what the files other than ours say about one definition.
type netplanState struct {
	dhcp4    bool
	renderer string
	problem  string // why the other files stop a drop-in from working
}

func isV4Entry(s string) bool { return s != "" && !strings.Contains(s, ":") }

// netplanOthers reads what the files other than ours say about a definition. A list in a later file is added to
// the earlier one (it cannot take an entry away), so a fixed address, a route or a gateway set in another file
// cannot be changed by a file of ours, and a file that sorts after ours would override it.
func netplanOthers(files []netplanFile, ours, id string) netplanState {
	var st netplanState
	for _, f := range files {
		if f.name == filepath.Base(ours) {
			continue
		}
		if r, _ := f.net["renderer"].(string); r != "" {
			st.renderer = r
		}
		d := asMap(asMap(f.net["ethernets"])[id])
		if d == nil {
			continue
		}
		if r, _ := d["renderer"].(string); r != "" {
			st.renderer = r
		}
		if v, ok := d["dhcp4"]; ok {
			st.dhcp4 = v == true || v == "true" || v == "yes"
			if f.name > filepath.Base(ours) && st.problem == "" {
				st.problem = f.name + " is read after the file this page writes and sets dhcp4, so it would override the change"
			}
		}
		for _, a := range asList(d["addresses"]) {
			s, _ := a.(string)
			if m := asMap(a); m != nil {
				for k := range m {
					s = k
				}
			}
			if isV4Entry(s) && st.problem == "" {
				st.problem = f.name + " sets a fixed IPv4 address on " + id + ", which a second file cannot change; change it there"
			}
		}
		for _, r := range asList(d["routes"]) {
			to, _ := asMap(r)["to"].(string)
			if (to == "default" || to == "0.0.0.0/0") && st.problem == "" {
				st.problem = f.name + " sets a default route on " + id + ", which a second file cannot change; change it there"
			}
		}
		if _, ok := d["gateway4"]; ok && st.problem == "" {
			st.problem = f.name + " sets gateway4 on " + id + ", which a second file cannot change; change it there"
		}
	}
	return st
}

// netplanMember says whether something else is built on the interface: bonds, bridges and VLANs name it.
func netplanMember(files []netplanFile, ids []string) string {
	for _, f := range files {
		for _, sect := range []string{"bonds", "bridges", "vlans", "vrfs", "tunnels"} {
			for id, v := range asMap(f.net[sect]) {
				d := asMap(v)
				if l, _ := d["link"].(string); l != "" && containsStr(ids, l) {
					return id
				}
				for _, m := range asList(d["interfaces"]) {
					if s, _ := m.(string); containsStr(ids, s) {
						return id
					}
				}
			}
		}
	}
	return ""
}

// readOurNetplan reads the file this page wrote for an interface.
func readOurNetplan(e sysEnv, dev, id string) (nmIPv4, bool) {
	b, err := os.ReadFile(e.fs.path(netplanOurFile(dev)))
	if err != nil {
		return nmIPv4{}, false
	}
	var doc map[string]any
	if yaml.Unmarshal(b, &doc) != nil {
		return nmIPv4{}, false
	}
	d := asMap(asMap(asMap(asMap(doc["network"])["ethernets"])[id]))
	var v nmIPv4
	if d["dhcp4"] == true {
		v.Method = "auto"
		return v, true
	}
	v.Method = "manual"
	for _, a := range asList(d["addresses"]) {
		if s, _ := a.(string); s != "" {
			v.Addresses = append(v.Addresses, s)
		}
	}
	for _, r := range asList(d["routes"]) {
		if via, _ := asMap(r)["via"].(string); via != "" {
			v.Gateway = via
		}
	}
	return v, true
}

// ourFileProblem says why the file this page writes cannot be used: one of that name that the person wrote.
func ourFileProblem(e sysEnv, path string) string {
	b, err := os.ReadFile(e.fs.path(path))
	switch {
	case err == nil && !strings.HasPrefix(string(b), netplanMarker):
		return path + " exists and was not written by Pi Controller, so it is not replaced. Move it away or change it by hand"
	case err != nil && !os.IsNotExist(err):
		return path + " could not be read: " + err.Error()
	}
	return ""
}

type netplanBackend struct{}

func (netplanBackend) name() string { return "netplan" }

// netplanGenerated says whether a path under /run is one netplan generates.
func netplanGenerated(name string) bool {
	return strings.HasPrefix(name, "10-netplan-") || strings.HasPrefix(name, "netplan-") || name == "10-globally-managed-devices.conf"
}

// netplanDrift tells whether the netplan files on disk differ from what is running. `netplan apply` applies every
// file, so another file's edit that was never applied would go live together with this change. It generates the
// configuration into a scratch directory and compares it with what netplan last generated under /run. A
// difference, or a check that cannot be made, is a reason to refuse. It returns "" when they match.
func netplanDrift(ctx context.Context, e sysEnv) string {
	scratch, err := os.MkdirTemp("", "pi-netplan-")
	if err != nil {
		return "netplan's files could not be compared with what is running (" + err.Error() + "), so nothing is changed blind"
	}
	defer os.RemoveAll(scratch)
	for _, d := range netplanDirs {
		m, _ := filepath.Glob(e.fs.path(d + "/*.yaml"))
		for _, f := range m {
			b, err := os.ReadFile(f)
			if err != nil {
				return "netplan's files could not be compared with what is running (" + err.Error() + "), so nothing is changed blind"
			}
			dst := filepath.Join(scratch, d, filepath.Base(f))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return "netplan's files could not be compared with what is running (" + err.Error() + "), so nothing is changed blind"
			}
			if err := os.WriteFile(dst, b, 0o600); err != nil {
				return "netplan's files could not be compared with what is running (" + err.Error() + "), so nothing is changed blind"
			}
		}
	}
	if out, err := e.run(ctx, netplanBin, "generate", "--root-dir", scratch); err != nil {
		return "netplan could not check its files against what is running (" + firstLine(string(out), err) + "), so nothing is changed blind"
	}
	var differ []string
	for _, dir := range []string{"/run/systemd/network", "/run/NetworkManager/system-connections", "/run/NetworkManager/conf.d"} {
		want := map[string][]byte{}
		ents, _ := os.ReadDir(filepath.Join(scratch, dir))
		for _, en := range ents {
			if b, err := os.ReadFile(filepath.Join(scratch, dir, en.Name())); err == nil && netplanGenerated(en.Name()) {
				want[en.Name()] = b
			}
		}
		have, _ := os.ReadDir(e.fs.path(dir))
		for _, en := range have {
			if !netplanGenerated(en.Name()) {
				continue
			}
			b, err := os.ReadFile(e.fs.path(dir + "/" + en.Name()))
			if w, ok := want[en.Name()]; !ok || err != nil || string(w) != string(b) {
				differ = append(differ, en.Name())
			}
			delete(want, en.Name())
		}
		for n := range want {
			differ = append(differ, n)
		}
	}
	if len(differ) == 0 {
		return ""
	}
	sort.Strings(differ)
	msg := "the netplan files on disk differ from what is running (" + strings.Join(differ, ", ") + "), and `netplan apply` would put every file live, so someone's unapplied edit would go live with this change"
	if edited := netplanEditedSince(e); len(edited) > 0 {
		msg += ". Files changed since netplan last generated: " + strings.Join(edited, ", ")
	}
	return msg + ". Apply or undo that edit first"
}

// netplanEditedSince names the netplan files changed after the newest generated file under /run.
func netplanEditedSince(e sysEnv) []string {
	var newest time.Time
	for _, dir := range []string{"/run/systemd/network", "/run/NetworkManager/system-connections"} {
		have, _ := os.ReadDir(e.fs.path(dir))
		for _, en := range have {
			if fi, err := en.Info(); err == nil && netplanGenerated(en.Name()) && fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
		}
	}
	if newest.IsZero() {
		return nil
	}
	var out []string
	for _, d := range netplanDirs {
		m, _ := filepath.Glob(e.fs.path(d + "/*.yaml"))
		for _, f := range m {
			if fi, err := os.Stat(f); err == nil && fi.ModTime().After(newest) {
				out = append(out, filepath.Base(f))
			}
		}
	}
	sort.Strings(out)
	return out
}

func (netplanBackend) lookup(ctx context.Context, e sysEnv, dev string, checkDrift bool) (id string, st netplanState, why string) {
	// netplan apply restarts every interface it manages, and its effect on the one that carries a node's root disk
	// is not proven, so a node that boots from the network gets no netplan change, even to another interface.
	if netboot, w := detectNetboot(e.fs); netboot {
		return "", st, "this node boots from the network (" + w + "), and `netplan apply` restarts every interface netplan manages, so no netplan change is made here until that is proven safe on a network-booted node"
	}
	files, err := readNetplan(e)
	if err != nil {
		return "", st, "netplan's files could not be read completely (" + err.Error() + "), so nothing is changed blind"
	}
	ids := netplanIDs(files, dev)
	switch len(ids) {
	case 0:
		return "", st, dev + " is not set up in netplan (it may come from another tool), so netplan is not used to change it"
	case 1:
	default:
		return "", st, dev + " is described by several netplan definitions (" + strings.Join(ids, ", ") + "); change it by hand"
	}
	id = ids[0]
	if m := netplanMember(files, ids); m != "" {
		return "", st, dev + " is part of " + m + " in netplan, so its address is not changed from here"
	}
	if msg := ourFileProblem(e, netplanOurFile(dev)); msg != "" {
		return "", st, msg
	}
	st = netplanOthers(files, netplanOurFile(dev), id)
	if strings.EqualFold(st.renderer, "NetworkManager") {
		return "", st, "netplan hands " + dev + " to NetworkManager, which is not running"
	}
	if st.problem != "" {
		return "", st, st.problem
	}
	if checkDrift {
		if w := netplanDrift(ctx, e); w != "" {
			return "", st, w
		}
	}
	return id, st, ""
}

func (b netplanBackend) target(ctx context.Context, e sysEnv, dev string) (nmIPv4, string) {
	id, st, why := b.lookup(ctx, e, dev, true)
	if why != "" {
		return nmIPv4{}, why
	}
	if v, ok := readOurNetplan(e, dev, id); ok {
		return v, ""
	}
	if st.dhcp4 {
		return nmIPv4{Method: "auto"}, ""
	}
	return nmIPv4{Method: "manual"}, ""
}

func (netplanBackend) body(id string, next nmIPv4) []byte {
	var sb strings.Builder
	sb.WriteString(netplanMarker + " Delete this file to go back to the other netplan files.\nnetwork:\n  version: 2\n  ethernets:\n    " + yamlKey(id) + ":\n")
	if next.Method == "auto" {
		sb.WriteString("      dhcp4: true\n")
		return []byte(sb.String())
	}
	sb.WriteString("      dhcp4: false\n")
	if len(next.Addresses) > 0 {
		sb.WriteString("      addresses: [" + strings.Join(next.Addresses, ", ") + "]\n")
	}
	if next.Gateway != "" {
		sb.WriteString("      routes:\n        - to: 0.0.0.0/0\n          via: " + next.Gateway + "\n")
	}
	return []byte(sb.String())
}

// yamlKey quotes an id that is not a plain word.
func yamlKey(id string) string {
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return fmt.Sprintf("%q", id)
		}
	}
	return id
}

func (b netplanBackend) set(ctx context.Context, e sysEnv, s *stepper, dev string, _, next nmIPv4) error {
	id, _, why := b.lookup(ctx, e, dev, true)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	for _, a := range next.Addresses {
		if p, err := netip.ParsePrefix(a); err != nil || !p.Addr().Is4() {
			return fmt.Errorf("%q is not an IPv4 address with its prefix", a)
		}
	}
	// Undo steps run last first: the file is put back (or removed), then netplan is told to use it.
	s.record([]string{netplanBin, "apply"})
	if err := s.writeFile(netplanOurFile(dev), b.body(id, next), 0o600); err != nil {
		return err
	}
	if err := s.run(ctx, nil, netplanBin, "generate"); err != nil {
		return err
	}
	return s.run(ctx, nil, netplanBin, "apply")
}

func (b netplanBackend) saved(ctx context.Context, e sysEnv, dev string) (nmIPv4, error) {
	// Not checked for drift: this runs after the change, and a check here must not turn a good change into a failure.
	id, _, why := b.lookup(ctx, e, dev, false)
	if why != "" {
		return nmIPv4{}, fmt.Errorf("%s", why)
	}
	v, ok := readOurNetplan(e, dev, id)
	if !ok {
		return nmIPv4{}, fmt.Errorf("the netplan file for %s is not there", dev)
	}
	return v, nil
}

func (netplanBackend) live(ctx context.Context, e sysEnv, dev string) ([]string, error) {
	return ipLive(ctx, e, dev)
}

func (netplanBackend) steps(dev string) []string {
	return []string{
		"write " + netplanOurFile(dev) + " (read after the other netplan files; they are not edited)",
		"check it with netplan generate",
		"netplan apply",
		"check the node still has the address, and that the controller can reach it to confirm",
	}
}
