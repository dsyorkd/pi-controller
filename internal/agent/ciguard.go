package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/agent/cirules"
)

// The guard for a node that runs build jobs. A job is code somebody pushed, so before anything may start, the node must
// show that the job user is kept off everything private on it. The guard sets that up and checks it again before every
// start and every few seconds while running: if the network rules are missing or changed, or cgroups v2 is gone, the
// runner is stopped. It never falls back to something weaker. Off until someone turns it on.

const (
	ciUser       = "pi-ci"
	ciRunnerUnit = "pi-ci-runner.service"
	ciRulesUnit  = "pi-ci-rules.service"
	ciGuardUnit  = "pi-ci-guard"

	ciTimerSuffix  = ".timer"
	ciExpectedFile = "expected.sha256"
	ciServersFile  = "expected.nameservers"
	ciFindNft      = "command -v nft"
)

// ciPaths are the files the guard reads and writes. Tests point them at a temporary folder.
type ciPaths struct {
	dir        string // rules, the expected hash
	systemd    string // where units are written
	subuid     string
	subgid     string
	maxUserNS  string
	cgroupRoot string
	systemdRun string   // exists when systemd is running
	resolvConf []string // files that list the node's name servers
}

func defaultCIPaths() ciPaths {
	return ciPaths{
		dir: "/etc/pi-controller/ci", systemd: "/etc/systemd/system", subuid: "/etc/subuid", subgid: "/etc/subgid",
		maxUserNS: "/proc/sys/user/max_user_namespaces", cgroupRoot: "/sys/fs/cgroup", systemdRun: "/run/systemd/system",
		resolvConf: []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"},
	}
}

// CIGuard sets up, checks and removes the job network rules of a runner node.
type CIGuard struct {
	r        CommandRunner
	p        ciPaths
	exe      string        // the agent's own binary, which the guard unit runs
	wait     time.Duration // how long to wait for the job user's cgroup after the user is made
	delegate string        // overrides the cgroup.controllers path in tests
}

// NewCIGuardForThisNode returns the guard that runs real commands on this node.
func NewCIGuardForThisNode() *CIGuard { return NewCIGuard(execRunner{}) }

// NewCIGuard returns the guard for this node.
func NewCIGuard(r CommandRunner) *CIGuard {
	exe, _ := os.Executable()
	return &CIGuard{r: r, p: defaultCIPaths(), exe: exe, wait: 20 * time.Second}
}

// CIParams is the one private address the jobs may reach: the git server.
type CIParams struct {
	GitAddr string
	GitPort int
}

func (g *CIGuard) out(ctx context.Context, name string, args ...string) (string, error) {
	b, err := g.r.Run(ctx, nil, name, args...)
	return strings.TrimSpace(string(b)), err
}

// have says whether a program is on the node.
func (g *CIGuard) have(ctx context.Context, tool string) bool {
	_, err := g.out(ctx, "sh", "-c", "command -v "+tool)
	return err == nil
}

// Preflight lists everything missing for running build jobs safely, each with the way out. Empty means ready.
func (g *CIGuard) Preflight(ctx context.Context) []string {
	var problems []string
	if st, err := os.Stat(g.p.systemdRun); err != nil || !st.IsDir() {
		problems = append(problems, "systemd is not running here: the runner and its guard are systemd units")
	}
	if err := g.cgroupsV2(ctx); err != nil {
		problems = append(problems, err.Error())
	}
	for _, t := range []struct{ tool, pkg string }{{"podman", "podman"}, {"nft", "nftables"}, {"newuidmap", "uidmap"}, {"newgidmap", "uidmap"}, {"loginctl", "systemd"}, {"useradd", "passwd"}, {"ip", "iproute2"}} {
		if !g.have(ctx, t.tool) {
			problems = append(problems, fmt.Sprintf("%s is missing: install the %s package", t.tool, t.pkg))
		}
	}
	if b, err := os.ReadFile(g.p.maxUserNS); err != nil {
		problems = append(problems, "the kernel does not say whether user namespaces are allowed ("+g.p.maxUserNS+" is unreadable)")
	} else if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); n < 1 {
		problems = append(problems, "user namespaces are switched off in this kernel (user.max_user_namespaces is 0)")
	}
	return problems
}

func (g *CIGuard) cgroupsV2(ctx context.Context) error {
	t, err := g.out(ctx, "stat", "-f", "-c", "%T", g.p.cgroupRoot)
	if err != nil || t != "cgroup2fs" {
		return errors.New("cgroups v2 is not in use here, so job limits for memory, processes and cpu cannot be enforced")
	}
	return nil
}

// Enable makes the job user, loads the rules, records what they must look like and installs the units that load
// them at boot and watch them. It starts no runner. A node that fails any step is left as it was found, as far as the
// steps before it can be undone, and the error names the piece.
func (g *CIGuard) Enable(ctx context.Context, p CIParams) error {
	if problems := g.Preflight(ctx); len(problems) > 0 {
		return fmt.Errorf("this node cannot run build jobs safely: %s", strings.Join(problems, "; "))
	}
	uid, err := g.ensureUser(ctx)
	if err != nil {
		return err
	}
	if err := g.checkDelegation(ctx, uid); err != nil {
		return err
	}
	// Processes that run under another user inside a container have host ids from this range, so the rules must judge
	// it too. If it cannot be read the guard does not turn on: it would leave those processes out.
	subs, err := userSubRanges(g.p.subuid, ciUser)
	if err != nil || len(subs) == 0 {
		return fmt.Errorf("cannot read the job user's sub-id range from %s, so the rules could not cover its containers' processes: %v", g.p.subuid, err)
	}
	servers, dropped, err := g.usableNameServers(ctx)
	if err != nil {
		return err
	}
	if len(servers) == 0 {
		return fmt.Errorf("jobs would have no way to look up names: none of this node's name servers can be opened to them%s. Point the node at a name server on another machine (its router, for one), then turn build jobs on again", droppedNote(dropped))
	}
	rules, err := cirules.Render(cirules.Params{JobUID: uid, SubIDs: subs, GitAddr: p.GitAddr, GitPort: p.GitPort, DNS: servers})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(g.p.dir, 0o700); err != nil {
		return fmt.Errorf("cannot keep the rules safely: %w", err)
	}
	rulesFile := filepath.Join(g.p.dir, "pi_ci.nft")
	if err := atomicWrite(rulesFile, []byte(rules), 0o600); err != nil {
		return err
	}
	nft, _ := g.out(ctx, "sh", "-c", ciFindNft)
	if out, err := g.out(ctx, nft, "-c", "-f", rulesFile); err != nil {
		return fmt.Errorf("the network rules do not load on this node: %s", oneLine([]byte(out)))
	}
	if out, err := g.out(ctx, nft, "-f", rulesFile); err != nil {
		return fmt.Errorf("could not load the network rules: %s", oneLine([]byte(out)))
	}
	listing, err := g.out(ctx, nft, "list", "table", "inet", cirules.Table)
	if err != nil || listing == "" {
		return errors.New("the network rules were loaded but cannot be read back")
	}
	if err := atomicWrite(filepath.Join(g.p.dir, ciExpectedFile), []byte(digest(listing)+"\n"), 0o600); err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(g.p.dir, ciServersFile), []byte(serverKey(servers)+"\n"), 0o600); err != nil {
		return err
	}
	if err := g.writeUnits(ctx, nft, rulesFile); err != nil {
		return err
	}
	return nil
}

// ensureUser makes the unprivileged job user with its own home, subordinate ids and a user manager that stays up, and
// returns its id. Nothing of any other user's home is opened up for it.
func (g *CIGuard) ensureUser(ctx context.Context) (int, error) {
	if _, err := g.out(ctx, "id", "-u", ciUser); err != nil {
		if out, err := g.out(ctx, "useradd", "--create-home", "--shell", "/usr/sbin/nologin", ciUser); err != nil {
			return 0, fmt.Errorf("could not make the job user %s: %s", ciUser, oneLine([]byte(out)))
		}
	}
	idText, err := g.out(ctx, "id", "-u", ciUser)
	uid, convErr := strconv.Atoi(idText)
	if err != nil || convErr != nil || uid < 1 {
		return 0, fmt.Errorf("could not read the job user's id (%q)", idText)
	}
	for _, f := range []struct{ path, flag string }{{g.p.subuid, "--add-subuids"}, {g.p.subgid, "--add-subgids"}} {
		start, ok, err := subRange(f.path, ciUser)
		if err != nil {
			return 0, err
		}
		if !ok {
			if out, err := g.out(ctx, "usermod", f.flag, fmt.Sprintf("%d-%d", start, start+65535), ciUser); err != nil {
				return 0, fmt.Errorf("could not give %s its own id range: %s", ciUser, oneLine([]byte(out)))
			}
		}
	}
	if out, err := g.out(ctx, "loginctl", "enable-linger", ciUser); err != nil {
		return 0, fmt.Errorf("could not keep the job user's session manager running: %s", oneLine([]byte(out)))
	}
	return uid, nil
}

// nameServers lists the IPv4 name servers the node's resolver files name. Jobs reach these on port 53 only: without
// them a job could not look up a name when the node's resolver is a private address (the router or the VPC's).
// IPv6 ones are left out because jobs have no IPv6. A file that cannot be read is skipped.
func nameServers(files []string) []string {
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			fields := strings.Fields(l)
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			if a, err := netip.ParseAddr(fields[1]); err == nil && a.Is4() && !contains(out, a.String()) {
				out = append(out, a.String())
			}
		}
	}
	return out
}

// usableNameServers lists the name servers jobs may be allowed to ask (the stub resolver when the node uses it, then at
// most cirules.MaxNameServers others), and the ones left out with why. A name server is left out when it is an address
// of this node itself (a node running Pi-hole, dnsmasq or the fleet's DNS lists itself, and opening it would open that
// service to jobs), loopback other than the stub, unspecified, multicast or link-local. If the node's addresses cannot
// be read the answer is an error, never a guess.
func (g *CIGuard) usableNameServers(ctx context.Context) (servers, dropped []string, err error) {
	own, err := g.nodeAddrs(ctx)
	if err != nil {
		return nil, nil, err
	}
	others := 0
	for _, s := range nameServers(g.p.resolvConf) {
		a, _ := netip.ParseAddr(s)
		switch {
		case s == cirules.StubResolver:
			servers = append(servers, s)
		case contains(own, s):
			dropped = append(dropped, s+" (this node itself)")
		case cirules.UnusableNameServer(a) != "":
			dropped = append(dropped, s+" ("+cirules.UnusableNameServer(a)+")")
		case others >= cirules.MaxNameServers:
			dropped = append(dropped, s+" (more than "+strconv.Itoa(cirules.MaxNameServers)+" are not allowed)")
		default:
			others++
			servers = append(servers, s)
		}
	}
	return servers, dropped, nil
}

// nodeAddrs lists the node's own IPv4 addresses.
func (g *CIGuard) nodeAddrs(ctx context.Context) ([]string, error) {
	out, err := g.out(ctx, "ip", "-o", "-4", "addr", "show")
	if err != nil {
		return nil, fmt.Errorf("cannot read the node's own addresses: %s", oneLine([]byte(out)))
	}
	var addrs []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		for i, w := range f {
			if w == "inet" && i+1 < len(f) {
				if pfx, err := netip.ParsePrefix(f[i+1]); err == nil {
					addrs = append(addrs, pfx.Addr().String())
				}
			}
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("the node reports no IPv4 address of its own")
	}
	return addrs, nil
}

func serverKey(servers []string) string {
	s := append([]string(nil), servers...)
	sort.Strings(s)
	return strings.Join(s, ",")
}

func droppedNote(dropped []string) string {
	if len(dropped) == 0 {
		return " (it lists none)"
	}
	return " (left out: " + strings.Join(dropped, ", ") + ")"
}

// userSubRanges returns the user's sub-id ranges from a /etc/subuid style file.
func userSubRanges(path, user string) ([]cirules.IDRange, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []cirules.IDRange
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(strings.TrimSpace(l), ":")
		if len(f) != 3 || f[0] != user {
			continue
		}
		start, e1 := strconv.Atoi(f[1])
		count, e2 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || start < 1 || count < 1 {
			return nil, fmt.Errorf("the line for %s in %s is not a usable range", user, path)
		}
		out = append(out, cirules.IDRange{Start: start, Count: count})
	}
	return out, nil
}

// subRange says whether the user already has a range in the file and, when not, where a free range of 65536 starts.
func subRange(path, user string) (start int, has bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return 0, false, fmt.Errorf("cannot read %s: %w", path, err)
	}
	next := 100000
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(strings.TrimSpace(l), ":")
		if len(f) != 3 {
			continue
		}
		if f[0] == user {
			return 0, true, nil
		}
		s, e1 := strconv.Atoi(f[1])
		n, e2 := strconv.Atoi(f[2])
		if e1 == nil && e2 == nil && s+n > next {
			next = s + n
		}
	}
	return next, false, nil
}

// checkDelegation waits for the job user's cgroup and checks that memory, pids and cpu limits can be set inside it.
func (g *CIGuard) checkDelegation(ctx context.Context, uid int) error {
	path := g.delegate
	if path == "" {
		path = filepath.Join(g.p.cgroupRoot, "user.slice", fmt.Sprintf("user-%d.slice", uid), fmt.Sprintf("user@%d.service", uid), "cgroup.controllers")
	}
	deadline := time.Now().Add(g.wait)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			have := strings.Fields(string(b))
			var missing []string
			for _, want := range []string{"memory", "pids", "cpu"} {
				if !contains(have, want) {
					missing = append(missing, want)
				}
			}
			if len(missing) > 0 {
				return fmt.Errorf("this node does not hand %s limits to the job user (systemd's Delegate= for user sessions): jobs would run without them", strings.Join(missing, " and "))
			}
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return errors.New("the job user's session manager did not start, so its limits cannot be checked")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// writeUnits installs the unit that loads the rules at boot and the timer that runs the guard check every ten seconds.
// The runner unit itself (added with the runner) must order itself after the rules unit and start with the check.
func (g *CIGuard) writeUnits(ctx context.Context, nft, rulesFile string) error {
	units := map[string]string{
		ciRulesUnit:                 "[Unit]\nDescription=Pi Controller: network rules for build jobs\nAfter=nftables.service\nBefore=network-pre.target\nWants=network-pre.target\n\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=" + nft + " -f " + rulesFile + "\nExecStop=-" + nft + " delete table inet " + cirules.Table + "\n\n[Install]\nWantedBy=multi-user.target\n",
		ciGuardUnit + ".service":    "[Unit]\nDescription=Pi Controller: stop build jobs when their network rules are gone\n\n[Service]\nType=oneshot\nExecStart=" + g.exe + " ci-check --stop-unit " + ciRunnerUnit + "\n",
		ciGuardUnit + ciTimerSuffix: "[Unit]\nDescription=Pi Controller: check the build job network rules\n\n[Timer]\nOnBootSec=10s\nOnUnitActiveSec=10s\nAccuracySec=1s\n\n[Install]\nWantedBy=timers.target\n",
	}
	for name, text := range units {
		if err := atomicWrite(filepath.Join(g.p.systemd, name), []byte(text), 0o644); err != nil {
			return fmt.Errorf("could not write %s: %w", name, err)
		}
	}
	for _, step := range [][]string{{"daemon-reload"}, {"enable", ciRulesUnit}, {"enable", "--now", ciGuardUnit + ciTimerSuffix}} {
		if out, err := g.out(ctx, "systemctl", step...); err != nil {
			return fmt.Errorf("systemctl %s failed: %s", strings.Join(step, " "), oneLine([]byte(out)))
		}
	}
	return nil
}

// Check is what must hold before any job starts and while it runs: cgroups v2 in use, and the job network rules in
// place exactly as they were recorded. Anything else, including not being able to tell, is a refusal.
func (g *CIGuard) Check(ctx context.Context) error {
	want, err := os.ReadFile(filepath.Join(g.p.dir, ciExpectedFile))
	if err != nil {
		return errors.New("build jobs are not set up on this node: the expected rules were never recorded")
	}
	if err := g.cgroupsV2(ctx); err != nil {
		return err
	}
	nft, _ := g.out(ctx, "sh", "-c", ciFindNft)
	if nft == "" {
		return errors.New("nft is missing, so the job network rules cannot be checked")
	}
	listing, err := g.out(ctx, nft, "list", "table", "inet", cirules.Table)
	if err != nil || listing == "" {
		return errors.New("the job network rules are missing")
	}
	recorded, err := os.ReadFile(filepath.Join(g.p.dir, ciServersFile))
	if err != nil {
		return errors.New("build jobs are not set up on this node: the name servers jobs may ask were never recorded")
	}
	now, _, err := g.usableNameServers(ctx)
	if err != nil {
		return fmt.Errorf("the node's name servers cannot be checked: %w", err)
	}
	if serverKey(now) != strings.TrimSpace(string(recorded)) {
		return fmt.Errorf("the node's name servers changed (the rules allow %q, the node now lists %q): turn build jobs off and on again", strings.TrimSpace(string(recorded)), serverKey(now))
	}
	if digest(listing) != strings.TrimSpace(string(want)) {
		return errors.New("the job network rules were changed (or nftables was updated and lists them differently): turn build jobs off and on again")
	}
	return nil
}

// StopIfUnsafe runs the check and, when it fails, stops the runner unit. A stop that fails is not trusted: the unit is
// then killed, and so is everything the job user runs. It returns the check's error, joined with any failure to stop.
func (g *CIGuard) StopIfUnsafe(ctx context.Context, unit string) error {
	err := g.Check(ctx)
	if err == nil {
		return nil
	}
	if unit == "" {
		return err
	}
	out, stopErr := g.out(ctx, "systemctl", "stop", unit)
	if stopErr == nil {
		return err
	}
	errs := []error{err, fmt.Errorf("could not stop %s: %s", unit, oneLine([]byte(out)))}
	if kout, kerr := g.out(ctx, "systemctl", "kill", "--signal=SIGKILL", unit); kerr != nil {
		errs = append(errs, fmt.Errorf("could not kill %s: %s", unit, oneLine([]byte(kout))))
	}
	if kout, kerr := g.out(ctx, "pkill", "-KILL", "-u", ciUser); kerr != nil && kout != "" {
		errs = append(errs, fmt.Errorf("could not kill the job user's processes: %s", oneLine([]byte(kout))))
	}
	return errors.Join(errs...)
}

// Disable stops the runner, removes the rules, the guard and its units. The job user and its home stay: they may hold
// a person's work, and removing them is the person's choice.
func (g *CIGuard) Disable(ctx context.Context) error {
	var errs []error
	for _, step := range [][]string{{"stop", ciRunnerUnit}, {"disable", "--now", ciGuardUnit + ciTimerSuffix}, {"disable", "--now", ciRulesUnit}} {
		_, _ = g.out(ctx, "systemctl", step...)
	}
	if nft, _ := g.out(ctx, "sh", "-c", ciFindNft); nft != "" {
		_, _ = g.out(ctx, nft, "delete", "table", "inet", cirules.Table)
	}
	for _, f := range []string{ciRulesUnit, ciGuardUnit + ".service", ciGuardUnit + ciTimerSuffix} {
		if err := os.Remove(filepath.Join(g.p.systemd, f)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	for _, f := range []string{"pi_ci.nft", ciExpectedFile, ciServersFile} {
		if err := os.Remove(filepath.Join(g.p.dir, f)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	_, _ = g.out(ctx, "systemctl", "daemon-reload")
	return errors.Join(errs...)
}
