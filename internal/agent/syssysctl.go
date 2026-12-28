package agent

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Runtime kernel settings (sysctl). Only a short list of well understood keys is offered, each with its range and
// what can go wrong. A change goes into one file of Pi Controller's own, takes effect at once, is read back from
// the kernel, and is rolled back unless it is confirmed like any other change. The person's own files in
// /etc/sysctl.d and /etc/sysctl.conf are never edited; one that would override ours at the next start stops the
// change, because a setting that silently disappears at the next restart is worse than none.

const (
	changeKindSysctl = "sysctl"
	sysctlOurFile    = "/etc/sysctl.d/90-pi-controller.conf"
	sysctlOurBase    = "90-pi-controller.conf"
	sysctlBin        = "sysctl"
)

type sysctlDef struct {
	key, desc string
	min, max  int64
	// risky says what can go wrong with this value, or "" when nothing notable can. A value with a warning needs
	// the person's yes.
	risky func(v int64) string
	// guard refuses a value that would break something running on this node.
	guard func(ctx context.Context, e sysEnv, v int64) string
}

// ipv6Reliance says what this node depends on IPv6 for, or "" when nothing was found: the address the controller
// calls from, the default route, the address K3s was told to use, or a root filesystem on the network.
func ipv6Reliance(ctx context.Context, e sysEnv) string {
	isV6 := func(h string) bool {
		a, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(h), "[]"))
		return err == nil && !a.Unmap().Is4()
	}
	if h := peerHost(ctx); h != "" && isV6(h) {
		return "the controller reaches it over IPv6 (" + h + ")"
	}
	if dev := ipv6DefaultRouteDev(e.fs); dev != "" {
		return "its default route is IPv6 (through " + dev + ")"
	}
	_, ips := k3sConfigIfaces(ctx, e)
	for _, ip := range ips {
		if isV6(ip) {
			return "K3s is set to use the IPv6 address " + strings.TrimSpace(ip)
		}
	}
	if entries, err := parseMounts(e.fs); err == nil {
		for _, m := range entries {
			if m.target == "/" && networkFS[m.fstype] && (strings.Contains(m.source, "[") || strings.Count(m.source, ":") > 1) {
				return "its root filesystem is on the network over IPv6 (" + m.source + ")"
			}
		}
	}
	if b, err := os.ReadFile(e.fs.path("/proc/cmdline")); err == nil {
		for _, f := range strings.Fields(string(b)) {
			if (strings.HasPrefix(f, "nfsroot=") || strings.HasPrefix(f, "netroot=")) && strings.Contains(f, "[") {
				return "its root filesystem is on the network over IPv6 (" + f + ")"
			}
		}
	}
	return ""
}

// ipv6DefaultRouteDev finds the interface of an IPv6 default route in /proc/net/ipv6_route (the kernel's reject
// routes on lo are not one).
func ipv6DefaultRouteDev(fs netFS) string {
	b, err := os.ReadFile(fs.path("/proc/net/ipv6_route"))
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		// destination, prefix length, source, prefix length, next hop, metric, refcount, use, flags, device
		if len(f) < 10 || f[0] != "00000000000000000000000000000000" || f[1] != "00" || f[9] == "lo" {
			continue
		}
		if fl, err := strconv.ParseUint(f[8], 16, 32); err == nil && fl&0x1 != 0 && fl&0x200 == 0 { // RTF_UP, not a reject route
			return f[9]
		}
	}
	return ""
}

func unitActiveNow(ctx context.Context, e sysEnv, unit string) bool {
	out, _ := e.run(ctx, systemctl, "is-active", unit)
	return strings.TrimSpace(string(out)) == "active"
}

// clusterRuns says what on the node needs IP forwarding and bridged traffic to go through iptables.
func clusterRuns(ctx context.Context, e sysEnv) string {
	if !e.has(systemctl) {
		return ""
	}
	for _, u := range []string{"k3s", "k3s-agent", "docker", "containerd"} {
		if unitActiveNow(ctx, e, u) {
			return u
		}
	}
	return ""
}

var sysctlDefs = []sysctlDef{
	{key: "vm.swappiness", desc: "How eagerly the kernel moves memory to swap (0 to 100). Lower keeps more in memory.", min: 0, max: 100},
	{key: "vm.max_map_count", desc: "How many memory areas one program may have. Some databases and search engines ask for 262144.", min: 65530, max: 2147483647},
	{key: "fs.inotify.max_user_watches", desc: "How many files one user may watch for changes. Raise it when tools report \"no space left on device\" for watches.", min: 8192, max: 4194304},
	{key: "fs.inotify.max_user_instances", desc: "How many file watchers one user may start. Kubernetes and file-sync tools can need more than the default.", min: 128, max: 65536},
	{key: "net.core.somaxconn", desc: "How many connections may wait to be accepted by one listening program.", min: 128, max: 65535},
	{key: "net.ipv4.ip_forward", desc: "Whether the node passes network traffic between its interfaces. Containers and Kubernetes need it on.", min: 0, max: 1,
		guard: func(ctx context.Context, e sysEnv, v int64) string {
			if u := clusterRuns(ctx, e); v == 0 && u != "" {
				return "turning off IP forwarding while " + u + " runs would cut its containers and pods off from the network"
			}
			return ""
		}},
	{key: "net.ipv6.conf.all.disable_ipv6", desc: "Turns IPv6 off on every interface (1) or leaves it on (0).", min: 0, max: 1,
		guard: func(ctx context.Context, e sysEnv, v int64) string {
			if v != 1 {
				return ""
			}
			if why := ipv6Reliance(ctx, e); why != "" {
				return "turning IPv6 off would cut this node off, because " + why + ", and putting the setting back later does not bring static IPv6 addresses back"
			}
			return ""
		},
		risky: func(v int64) string {
			if v == 1 {
				return "Turning IPv6 off removes every IPv6 address on every interface at once, static ones included. If the change is rolled back, the setting goes back to what it was, but static and DHCPv6 addresses do not come back by themselves: they return when the network is reapplied or the node restarts. Anything that reaches this node over IPv6 is cut off until then."
			}
			return ""
		}},
	{key: "net.bridge.bridge-nf-call-iptables", desc: "Whether bridged traffic goes through the firewall rules. Kubernetes networking needs it on.", min: 0, max: 1,
		guard: func(ctx context.Context, e sysEnv, v int64) string {
			if u := clusterRuns(ctx, e); v == 0 && u != "" {
				return "turning this off while " + u + " runs breaks the cluster's service routing"
			}
			return ""
		}},
	{key: "net.ipv4.conf.all.rp_filter", desc: "Drops packets that arrive on a different interface than the one a reply would leave by (1 strict, 2 loose, 0 off).", min: 0, max: 2,
		risky: func(v int64) string {
			if v == 1 {
				return "Strict reverse-path filtering drops traffic that arrives on a different interface than its reply would leave by, which breaks nodes with several networks or some cluster networking."
			}
			return ""
		}},
	{key: "kernel.panic", desc: "Seconds before the node restarts by itself after a kernel panic (0 waits forever).", min: 0, max: 3600,
		risky: func(v int64) string {
			if v > 0 {
				return "After a kernel panic the node restarts by itself after that many seconds, which can hide a fault and, on a node that panics at start-up, restart it again and again."
			}
			return ""
		}},
	{key: "vm.overcommit_memory", desc: "How the kernel answers requests for more memory than there is (0 guess, 1 always allow, 2 never over the limit).", min: 0, max: 2,
		risky: func(v int64) string {
			switch v {
			case 1:
				return "Always allowing memory requests means the kernel's out-of-memory killer, not the program asking, decides what dies when memory runs out."
			case 2:
				return "Refusing requests over the limit makes programs fail to start or to allocate while memory is still free; Kubernetes and databases are often the first to break."
			}
			return ""
		}},
}

func sysctlDefFor(key string) *sysctlDef {
	for i := range sysctlDefs {
		if sysctlDefs[i].key == key {
			return &sysctlDefs[i]
		}
	}
	return nil
}

func sysctlProcPath(key string) string { return "/proc/sys/" + strings.ReplaceAll(key, ".", "/") }

// sysctlLive reads what the kernel has now; present is false when the setting does not exist on this kernel.
func sysctlLive(e sysEnv, key string) (value string, present bool) {
	b, err := os.ReadFile(e.fs.path(sysctlProcPath(key)))
	if err != nil {
		return "", false
	}
	return strings.Join(strings.Fields(string(b)), " "), true
}

type sysctlSrc struct {
	path    string
	base    string
	ours    bool
	entries [][2]string // key, value, in file order
}

func parseSysctl(text string) [][2]string {
	var out [][2]string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		l = strings.TrimPrefix(l, "-")
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if strings.Contains(k, "/") {
			k = strings.ReplaceAll(k, "/", ".")
		}
		out = append(out, [2]string{k, strings.Join(strings.Fields(v), " ")})
	}
	return out
}

// sysctlSources lists the files the system reads, in the order they apply: the files of the sysctl.d folders by
// name (a name seen in an earlier folder hides the same name in a later one), then /etc/sysctl.conf.
func sysctlSources(e sysEnv) []sysctlSrc {
	dirs := []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d", "/usr/lib/sysctl.d", "/lib/sysctl.d"}
	seen := map[string]string{}
	for _, d := range dirs {
		ents, err := os.ReadDir(e.fs.path(d))
		if err != nil {
			continue
		}
		for _, en := range ents {
			if !strings.HasSuffix(en.Name(), ".conf") {
				continue
			}
			if _, dup := seen[en.Name()]; !dup {
				seen[en.Name()] = path.Join(d, en.Name())
			}
		}
	}
	var bases []string
	for b := range seen {
		bases = append(bases, b)
	}
	sort.Strings(bases)
	read := func(p string) (string, bool) {
		if t, err := os.Readlink(e.fs.path(p)); err == nil && t == "/dev/null" {
			return "", true // masked
		}
		b, err := os.ReadFile(e.fs.path(p))
		return string(b), err == nil
	}
	var out []sysctlSrc
	for _, b := range bases {
		text, _ := read(seen[b])
		out = append(out, sysctlSrc{path: seen[b], base: b, ours: seen[b] == sysctlOurFile, entries: parseSysctl(text)})
	}
	if text, ok := read("/etc/sysctl.conf"); ok {
		out = append(out, sysctlSrc{path: "/etc/sysctl.conf", base: "\xff/etc/sysctl.conf", entries: parseSysctl(text)})
	}
	return out
}

// sysctlLater is the last file that sets key and is read after ours, with the value it sets.
func sysctlLater(srcs []sysctlSrc, key string) (file, value string) {
	for _, s := range srcs {
		if s.ours || s.base <= sysctlOurBase {
			continue
		}
		for _, en := range s.entries {
			if en[0] == key {
				file, value = s.path, en[1]
			}
		}
	}
	return file, value
}

// sysctlEarlier is the last file read before ours that sets key.
func sysctlEarlier(srcs []sysctlSrc, key string) string {
	file := ""
	for _, s := range srcs {
		if s.ours || s.base >= sysctlOurBase {
			continue
		}
		for _, en := range s.entries {
			if en[0] == key {
				file = s.path
			}
		}
	}
	return file
}

// sysctlOurs reads what our own file sets.
func sysctlOurs(e sysEnv) map[string]string {
	out := map[string]string{}
	if b, err := os.ReadFile(e.fs.path(sysctlOurFile)); err == nil {
		for _, en := range parseSysctl(string(b)) {
			out[en[0]] = en[1]
		}
	}
	return out
}

func sysctlRange(d *sysctlDef) string { return fmt.Sprintf("%d to %d", d.min, d.max) }

// collectSysctl is what the page shows: every offered key with its running and saved value, whether a later file
// would override ours, and the files the system reads.
func collectSysctl(ctx context.Context, e sysEnv) *pb.GetSysctlResponse {
	resp := &pb.GetSysctlResponse{}
	srcs := sysctlSources(e)
	ours := sysctlOurs(e)
	for i := range sysctlDefs {
		d := &sysctlDefs[i]
		live, present := sysctlLive(e, d.key)
		k := &pb.SysctlKey{Key: d.key, Description: d.desc, Range: sysctlRange(d), Live: live, Present: present, Saved: ours[d.key]}
		if f, v := sysctlLater(srcs, d.key); f != "" {
			k.OverriddenBy, k.OverriddenValue = f, v
		}
		resp.Keys = append(resp.Keys, k)
	}
	for _, s := range srcs {
		f := &pb.SysctlFile{Path: s.path, Ours: s.ours}
		for _, en := range s.entries {
			if len(f.Settings) >= 200 {
				break
			}
			f.Settings = append(f.Settings, en[0]+" = "+en[1])
		}
		resp.Files = append(resp.Files, f)
	}
	resp.Netboot, _ = detectNetboot(e.fs)
	switch {
	case !e.has(sysctlBin):
		resp.Problem = "the sysctl tool (the procps package) is not installed, so settings cannot be changed from here"
	default:
		resp.Problem = ourFileProblem(e, sysctlOurFile)
	}
	resp.CanChange = resp.Problem == ""
	return resp
}

// GetSysctl reads the kernel settings the page offers.
func (s *AgentService) GetSysctl(ctx context.Context, _ *pb.GetSysctlRequest) (*pb.GetSysctlResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return collectSysctl(ctx, realSysEnv()), nil
}

type sysctlChange struct{}

type sysctlWanted struct {
	remove bool
	def    *sysctlDef
	value  int64
}

func cleanSysctl(c *pb.SystemChange) (sysctlWanted, error) {
	w := sysctlWanted{def: sysctlDefFor(strings.TrimSpace(c.GetSysctlKey()))}
	if w.def == nil {
		return w, status.Error(codes.InvalidArgument, "that setting is not one the page offers")
	}
	switch strings.TrimSpace(c.GetSysctlAction()) {
	case "remove":
		w.remove = true
		return w, nil
	case "set":
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "set" or "remove"`)
	}
	v, err := strconv.ParseInt(strings.TrimSpace(c.GetSysctlValue()), 10, 64)
	if err != nil {
		return w, status.Error(codes.InvalidArgument, "the value must be a whole number")
	}
	if v < w.def.min || v > w.def.max {
		return w, status.Errorf(codes.InvalidArgument, "%s must be %s", w.def.key, sysctlRange(w.def))
	}
	w.value = v
	return w, nil
}

// sysctlCheck says why a change is not made, and what the person must read before it is.
func sysctlCheck(ctx context.Context, e sysEnv, c *pb.SystemChange, w sysctlWanted) (refused string, warnings []string, needsAck bool) {
	key := w.def.key
	live, present := sysctlLive(e, key)
	ours := sysctlOurs(e)
	saved, hasSaved := ours[key]
	switch {
	case !e.has(sysctlBin):
		return "the sysctl tool (the procps package) is not installed, so settings cannot be changed from here", nil, false
	case !present:
		return "this kernel does not have " + key + " (a module such as br_netfilter may not be loaded)", nil, false
	}
	if msg := ourFileProblem(e, sysctlOurFile); msg != "" {
		return msg, nil, false
	}
	if netboot, why := detectNetboot(e.fs); netboot && strings.HasPrefix(key, "net.") && !c.GetAllowNetboot() {
		return netbootRefusedReason + " (" + why + ")", nil, false
	}
	srcs := sysctlSources(e)
	if w.remove {
		if !hasSaved {
			return "Pi Controller does not set " + key + ", so there is nothing to take away", nil, false
		}
		warnings = append(warnings, "The running value ("+live+") stays until the node restarts; after that the system's own setting applies.")
		return "", warnings, false
	}
	if w.def.guard != nil {
		if msg := w.def.guard(ctx, e, w.value); msg != "" {
			return msg, nil, false
		}
	}
	want := strconv.FormatInt(w.value, 10)
	if live == want && saved == want {
		return key + " is already " + want + ", here and in Pi Controller's file", nil, false
	}
	if f, v := sysctlLater(srcs, key); f != "" && v != want {
		return f + " sets " + key + " to " + v + " after Pi Controller's file, so this change would be undone at the next restart. Change it in that file instead", nil, false
	}
	if f := sysctlEarlier(srcs, key); f != "" {
		warnings = append(warnings, f+" also sets "+key+"; Pi Controller's file is read after it and wins.")
	}
	if w.def.risky != nil {
		if msg := w.def.risky(w.value); msg != "" {
			warnings = append(warnings, msg)
			needsAck = true
		}
	}
	return "", warnings, needsAck
}

func (sysctlChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanSysctl(c)
	if err != nil {
		return nil, err
	}
	live, _ := sysctlLive(e, w.def.key)
	ours := sysctlOurs(e)
	p := &pb.SystemChangePlan{Before: w.def.key + " = " + live}
	if v, ok := ours[w.def.key]; ok {
		p.Before += " (Pi Controller's file sets " + v + ")"
	}
	if w.remove {
		p.Summary = "Stop setting " + w.def.key
		p.After = "not set by Pi Controller; the running value stays " + live + " until the next restart"
		p.Steps = []string{"remove the line from " + sysctlOurFile}
	} else {
		p.Summary = fmt.Sprintf("Set %s to %d", w.def.key, w.value)
		p.After = fmt.Sprintf("%s = %d, now and after a restart", w.def.key, w.value)
		p.Steps = []string{"write " + sysctlOurFile, fmt.Sprintf("run sysctl -w %s=%d", w.def.key, w.value)}
	}
	refused, warnings, needs := sysctlCheck(ctx, e, c, w)
	p.Refused, p.Warnings = refused, warnings
	p.NeedsAck = p.Refused == "" && needs
	if p.Refused == "" && needs && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warning above and tick the box to go on.")
	}
	return p, nil
}

func (sysctlChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanSysctl(c)
	if err != nil {
		return err
	}
	refused, _, needsAck := sysctlCheck(ctx, e, c, w)
	if refused != "" {
		return fmt.Errorf("%s", refused)
	}
	if needsAck && !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "this value has a warning; confirm that you have read it")
	}
	key := w.def.key
	before, _ := sysctlLive(e, key)
	ours := sysctlOurs(e)
	if w.remove {
		delete(ours, key)
	} else {
		ours[key] = strconv.FormatInt(w.value, 10)
	}
	var keys []string
	for k := range ours {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(netplanMarker + " Delete this file to go back to the system's own settings.\n")
	for _, k := range keys {
		b.WriteString(k + " = " + ours[k] + "\n")
	}
	if err := s.writeFile(sysctlOurFile, []byte(b.String()), 0o644); err != nil {
		return err
	}
	if w.remove {
		return nil
	}
	return s.run(ctx, []string{sysctlBin, "-w", key + "=" + before}, sysctlBin, "-w", key+"="+strconv.FormatInt(w.value, 10))
}

func (sysctlChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanSysctl(c)
	if err != nil {
		return err
	}
	saved, has := sysctlOurs(e)[w.def.key]
	if w.remove {
		if has {
			return fmt.Errorf("%s is still in %s", w.def.key, filepath.Base(sysctlOurFile))
		}
		return nil
	}
	want := strconv.FormatInt(w.value, 10)
	if live, _ := sysctlLive(e, w.def.key); live != want {
		return fmt.Errorf("the kernel reports %s = %s, not %s", w.def.key, live, want)
	}
	if saved != want {
		return fmt.Errorf("%s does not hold the setting", sysctlOurFile)
	}
	return nil
}
