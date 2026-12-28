package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ciNode stands in for a node: a command runner that answers the way a healthy node does until a test breaks one thing.
type ciNode struct {
	mu       sync.Mutex
	calls    []string
	listing  string          // what `nft list table` prints; "" means the table is missing
	missing  map[string]bool // tools that are not installed
	cgroup   string
	failNext map[string]string // command prefix -> error text
	users    map[string]int
	subuid   string // the file usermod writes to; "" means usermod records nothing
	addrs    string // what `ip -o -4 addr show` prints
}

func (n *ciNode) Run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	n.calls = append(n.calls, line)
	for prefix, msg := range n.failNext {
		if strings.HasPrefix(line, prefix) {
			return []byte(msg), errors.New(msg)
		}
	}
	switch {
	case name == "sh" && len(args) == 2 && strings.HasPrefix(args[1], "command -v "):
		tool := strings.TrimPrefix(args[1], "command -v ")
		if n.missing[tool] {
			return nil, errors.New("not found")
		}
		return []byte("/usr/sbin/" + tool + "\n"), nil
	case name == "ip":
		return []byte(n.addrs), nil
	case name == "stat":
		return []byte(n.cgroup + "\n"), nil
	case name == "id":
		if uid, ok := n.users[args[1]]; ok {
			return []byte(itoa(uid) + "\n"), nil
		}
		return nil, errors.New("no such user")
	case name == "usermod" && len(args) == 3 && args[0] == "--add-subuids" && n.subuid != "":
		// usermod --add-subuids START-END USER
		var a, b int
		_, _ = fmt.Sscanf(args[1], "%d-%d", &a, &b)
		f, _ := os.OpenFile(n.subuid, os.O_APPEND|os.O_WRONLY, 0o644)
		_, _ = fmt.Fprintf(f, "%s:%d:%d\n", args[2], a, b-a+1)
		_ = f.Close()
	case name == "useradd":
		n.users[args[len(args)-1]] = 1500
	case strings.HasSuffix(name, "nft") && len(args) > 0 && args[0] == "list":
		if n.listing == "" {
			return []byte("Error: No such file or directory"), errors.New("exit status 1")
		}
		return []byte(n.listing + "\n"), nil
	case strings.HasSuffix(name, "nft") && len(args) > 0 && args[0] == "-f":
		n.listing = "table inet pi_ci { rules as loaded }"
	case strings.HasSuffix(name, "nft") && len(args) > 0 && args[0] == "delete":
		n.listing = ""
	}
	return nil, nil
}

func itoa(i int) string { return strconv.Itoa(i) }

func (n *ciNode) ran(prefix string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func newCIGuard(t *testing.T, n *ciNode) *CIGuard {
	t.Helper()
	root := t.TempDir()
	must := func(path, text string) string {
		p := filepath.Join(root, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(text), 0o644))
		return p
	}
	g := &CIGuard{r: n, exe: "/usr/local/bin/pi-agent", wait: 100 * time.Millisecond, p: ciPaths{
		dir: filepath.Join(root, "ci"), systemd: filepath.Join(root, "units"), subuid: must("subuid", "alice:100000:65536\n"),
		subgid: must("subgid", "alice:100000:65536\n"), maxUserNS: must("max_user_namespaces", "15000\n"), cgroupRoot: filepath.Join(root, "cgroup"), systemdRun: root,
	}}
	require.NoError(t, os.MkdirAll(g.p.systemd, 0o755))
	g.delegate = must("controllers", "cpuset cpu io memory pids\n")
	g.p.resolvConf = []string{must("resolved.conf", "# managed\nnameserver 10.0.0.2\nnameserver fd00::53\nsearch lan\n"), must("resolv.conf", "nameserver 127.0.0.53\nnameserver 10.0.0.2\n"), filepath.Join(root, "missing.conf")}
	n.subuid = g.p.subuid
	return g
}

func healthyNode() *ciNode {
	return &ciNode{cgroup: "cgroup2fs", missing: map[string]bool{}, failNext: map[string]string{}, users: map[string]int{}, addrs: "1: lo    inet 127.0.0.1/8 scope host lo\n2: eth0    inet 192.168.1.9/24 brd 192.168.1.255 scope global eth0\n"}
}

func TestCIPreflightNamesEachMissingPiece(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	assert.Empty(t, g.Preflight(context.Background()), "a healthy node is ready")

	n.cgroup, n.missing = "tmpfs", map[string]bool{"podman": true, "newuidmap": true, "nft": true}
	require.NoError(t, os.WriteFile(g.p.maxUserNS, []byte("0\n"), 0o644))
	all := strings.Join(g.Preflight(context.Background()), "\n")
	for _, want := range []string{"cgroups v2 is not in use", "podman is missing: install the podman package", "newuidmap is missing: install the uidmap package", "nft is missing: install the nftables package", "user namespaces are switched off"} {
		assert.Contains(t, all, want)
	}
}

func TestCIEnableSetsUpTheUserTheRulesAndTheGuard(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	require.NoError(t, g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))

	assert.True(t, n.ran("useradd --create-home --shell /usr/sbin/nologin pi-ci"))
	assert.True(t, n.ran("usermod --add-subuids 165536-231071 pi-ci"), "a free id range after the existing one")
	assert.True(t, n.ran("loginctl enable-linger pi-ci"))
	assert.True(t, n.ran("systemctl enable --now pi-ci-guard.timer"))
	assert.False(t, n.ran("systemctl start pi-ci-runner"), "enabling never starts a runner")

	rules, err := os.ReadFile(filepath.Join(g.p.dir, "pi_ci.nft"))
	require.NoError(t, err)
	assert.Contains(t, string(rules), "meta skuid != { 1500, 165536-231071 } accept", "the job user and its whole sub-id range")
	assert.Contains(t, string(rules), "ip daddr 192.168.1.5 tcp dport 3030 accept")
	assert.Contains(t, string(rules), "ip daddr { 127.0.0.53, 10.0.0.2 } meta l4proto { tcp, udp } th dport 53 accept", "jobs may ask the node's name servers, port 53 only, IPv4 only, each once")
	st, err := os.Stat(filepath.Join(g.p.dir, "pi_ci.nft"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	guard, err := os.ReadFile(filepath.Join(g.p.systemd, "pi-ci-guard.service"))
	require.NoError(t, err)
	assert.Contains(t, string(guard), "ExecStart=/usr/local/bin/pi-agent ci-check --stop-unit pi-ci-runner.service")
	assert.NoError(t, g.Check(context.Background()), "right after enabling, the check passes")
}

func TestCIEnableRefusesAndChangesNothingWhenThePreflightFails(t *testing.T) {
	n := healthyNode()
	n.cgroup = "tmpfs"
	g := newCIGuard(t, n)
	err := g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cgroups v2")
	assert.False(t, n.ran("useradd"))
	assert.False(t, n.ran("sh -c command -v nft -f"))
	_, statErr := os.Stat(g.p.dir)
	assert.True(t, os.IsNotExist(statErr))
}

func TestCIEnableRefusesWhenLimitsCannotBeDelegated(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	require.NoError(t, os.WriteFile(g.delegate, []byte("cpu pids\n"), 0o644))
	err := g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "memory limits")
	_, statErr := os.Stat(filepath.Join(g.p.dir, "pi_ci.nft"))
	assert.True(t, os.IsNotExist(statErr), "no rules are written for a node that cannot hold its jobs to their limits")
}

func TestCIEnableRefusesBadAddresses(t *testing.T) {
	g := newCIGuard(t, healthyNode())
	for _, p := range []CIParams{{"fd00::5", 80}, {"10.0.0.1 accept", 80}, {"10.0.0.1", 0}} {
		assert.Error(t, g.Enable(context.Background(), p), "%+v", p)
	}
}

func TestCICheckRefusesWhenAnythingIsOffAndSaysWhat(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	ctx := context.Background()
	require.Error(t, g.Check(ctx), "before it is set up there is nothing to trust")
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	require.NoError(t, g.Check(ctx))

	n.listing = "table inet pi_ci { rules as loaded plus one accept }"
	assert.ErrorContains(t, g.Check(ctx), "were changed")
	n.listing = ""
	assert.ErrorContains(t, g.Check(ctx), "are missing")
	n.listing = "table inet pi_ci { rules as loaded }"
	require.NoError(t, g.Check(ctx))
	n.cgroup = "cgroup2fs-gone"
	assert.ErrorContains(t, g.Check(ctx), "cgroups v2")
	n.cgroup = "cgroup2fs"
	n.missing["nft"] = true
	assert.ErrorContains(t, g.Check(ctx), "cannot be checked", "not being able to tell is a refusal")
}

func TestCIStopIfUnsafeStopsTheRunnerOnlyWhenTheCheckFails(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	ctx := context.Background()
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	require.NoError(t, g.StopIfUnsafe(ctx, ciRunnerUnit))
	assert.False(t, n.ran("systemctl stop pi-ci-runner.service"))
	n.listing = ""
	require.Error(t, g.StopIfUnsafe(ctx, ciRunnerUnit))
	assert.True(t, n.ran("systemctl stop pi-ci-runner.service"))
	assert.False(t, n.ran("systemctl kill"), "a stop that worked needs no kill")
}

// A stop that fails must not leave the runner running unprotected: the unit and the job user's processes are killed,
// and every failure is reported.
func TestCIStopIfUnsafeKillsWhenTheStopFails(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	ctx := context.Background()
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	n.listing = ""
	n.failNext["systemctl stop"] = "Failed to stop pi-ci-runner.service: unit is busy"
	err := g.StopIfUnsafe(ctx, ciRunnerUnit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rules are missing", "the check's own error is kept")
	assert.Contains(t, err.Error(), "could not stop pi-ci-runner.service")
	assert.True(t, n.ran("systemctl kill --signal=SIGKILL pi-ci-runner.service"))
	assert.True(t, n.ran("pkill -KILL -u pi-ci"))

	// Even the kill can fail, and then that is reported too.
	n.failNext["systemctl kill"] = "Access denied"
	err = g.StopIfUnsafe(ctx, ciRunnerUnit)
	assert.ErrorContains(t, err, "could not kill pi-ci-runner.service")
}

// Without a readable sub-id range the rules would leave out the processes running under another user inside a
// container, so the guard does not turn on and writes no rules.
func TestCIEnableRefusesWithoutTheSubIDRange(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	n.subuid = "" // usermod records nothing, so the user has no range afterwards
	err := g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sub-id range")
	_, statErr := os.Stat(filepath.Join(g.p.dir, "pi_ci.nft"))
	assert.True(t, os.IsNotExist(statErr))
	assert.False(t, n.ran("sh -c command -v nft -f"))

	n2 := healthyNode()
	g2 := newCIGuard(t, n2)
	require.NoError(t, os.WriteFile(g2.p.subuid, []byte("pi-ci:0:65536\n"), 0o644)) // a range that would judge root
	assert.Error(t, g2.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
}

func TestTheRulesUnitLoadsAfterNftablesServiceAndTheGuardWatchesEveryTenSeconds(t *testing.T) {
	g := newCIGuard(t, healthyNode())
	require.NoError(t, g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	unit, err := os.ReadFile(filepath.Join(g.p.systemd, "pi-ci-rules.service"))
	require.NoError(t, err)
	assert.Contains(t, string(unit), "After=nftables.service", "Debian's default nftables config flushes every rule when it starts")
	timer, err := os.ReadFile(filepath.Join(g.p.systemd, "pi-ci-guard.timer"))
	require.NoError(t, err)
	assert.Contains(t, string(timer), "OnUnitActiveSec=10s")
}

func TestCIDisableRemovesTheRulesAndUnitsButKeepsTheUser(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	ctx := context.Background()
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	require.NoError(t, g.Disable(ctx))
	assert.Empty(t, n.listing)
	for _, f := range []string{filepath.Join(g.p.systemd, "pi-ci-guard.timer"), filepath.Join(g.p.dir, "expected.sha256")} {
		_, err := os.Stat(f)
		assert.True(t, os.IsNotExist(err), f)
	}
	assert.False(t, n.ran("userdel"), "the job user and its home are the person's to remove")
	assert.Error(t, g.Check(ctx), "after turning it off nothing is trusted")
}

// A node that runs its own name server (Pi-hole, dnsmasq, the fleet's DNS) lists itself, and opening that to jobs would
// open the node's own port 53. Loopback other than the stub, the unspecified address, multicast and link-local are not
// name servers jobs may ask either, and no more than three are kept.
func TestCIEnableLeavesOutNameServersThatAreTheNodeItselfOrCannotBeUsed(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	resolv := "nameserver 127.0.0.53\nnameserver 192.168.1.9\nnameserver 127.0.0.1\nnameserver 0.0.0.0\nnameserver 224.0.0.251\nnameserver 169.254.1.1\n" +
		"nameserver 10.0.0.1\nnameserver 10.0.0.2\nnameserver 10.0.0.3\nnameserver 10.0.0.4\n"
	g.p.resolvConf = []string{filepath.Join(filepath.Dir(g.delegate), "all.conf")}
	require.NoError(t, os.WriteFile(g.p.resolvConf[0], []byte(resolv), 0o644))
	require.NoError(t, g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	rules, err := os.ReadFile(filepath.Join(g.p.dir, "pi_ci.nft"))
	require.NoError(t, err)
	assert.Contains(t, string(rules), "ip daddr { 127.0.0.53, 10.0.0.1, 10.0.0.2, 10.0.0.3 } meta l4proto { tcp, udp } th dport 53 accept")
	for _, left := range []string{"192.168.1.9,", "127.0.0.1,", "0.0.0.0,", "224.0.0.251", "169.254.1.1", "10.0.0.4"} {
		assert.NotContains(t, string(rules), "th dport 53 accept"+left)
	}
	ns, err := os.ReadFile(filepath.Join(g.p.dir, "expected.nameservers"))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1,10.0.0.2,10.0.0.3,127.0.0.53\n", string(ns))
}

func TestCIEnableRefusesWhenNoNameServerCanBeOpenedToJobs(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	g.p.resolvConf = []string{filepath.Join(filepath.Dir(g.delegate), "own.conf")}
	require.NoError(t, os.WriteFile(g.p.resolvConf[0], []byte("nameserver 127.0.0.1\nnameserver 192.168.1.9\n"), 0o644))
	err := g.Enable(context.Background(), CIParams{GitAddr: "192.168.1.5", GitPort: 3030})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no way to look up names")
	assert.Contains(t, err.Error(), "192.168.1.9 (this node itself)")
	assert.Contains(t, err.Error(), "127.0.0.1 (this node itself)")
	_, statErr := os.Stat(filepath.Join(g.p.dir, "pi_ci.nft"))
	assert.True(t, os.IsNotExist(statErr), "no rules are written and no runner may start")
	assert.False(t, n.ran("systemctl enable"))
}

// If the node's name servers change after the rules were made (a new DHCP lease, a Pi-hole installed), the check
// refuses and says what to do; it never rewrites the rules itself.
func TestCICheckRefusesWhenTheNodesNameServersChanged(t *testing.T) {
	n := healthyNode()
	g := newCIGuard(t, n)
	ctx := context.Background()
	require.NoError(t, g.Enable(ctx, CIParams{GitAddr: "192.168.1.5", GitPort: 3030}))
	require.NoError(t, g.Check(ctx))
	before, _ := os.ReadFile(filepath.Join(g.p.dir, "pi_ci.nft"))

	original, _ := os.ReadFile(g.p.resolvConf[1])
	require.NoError(t, os.WriteFile(g.p.resolvConf[1], []byte("nameserver 127.0.0.53\nnameserver 10.0.0.2\nnameserver 10.0.0.77\n"), 0o644))
	err := g.Check(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "name servers changed")
	assert.Contains(t, err.Error(), "turn build jobs off and on again")
	after, _ := os.ReadFile(filepath.Join(g.p.dir, "pi_ci.nft"))
	assert.Equal(t, string(before), string(after), "the check does not change the rules by itself")
	assert.Error(t, g.StopIfUnsafe(ctx, ciRunnerUnit))
	assert.True(t, n.ran("systemctl stop pi-ci-runner.service"), "the guard stops the runner until someone turns jobs off and on")

	// The node itself becoming a name server of its own list is a change too.
	require.NoError(t, os.WriteFile(g.p.resolvConf[1], original, 0o644))
	require.NoError(t, g.Check(ctx), "back as it was, the check passes again")
	n.failNext["ip "] = "ip: command failed"
	assert.ErrorContains(t, g.Check(ctx), "cannot be checked", "not being able to tell is a refusal")
}

func TestSubRange(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "subuid")
	require.NoError(t, os.WriteFile(f, []byte("a:100000:65536\nb:165536:65536\nbad line\n"), 0o644))
	start, has, err := subRange(f, "pi-ci")
	require.NoError(t, err)
	assert.False(t, has)
	assert.Equal(t, 231072, start)
	_, has, _ = subRange(f, "b")
	assert.True(t, has)
	start, has, err = subRange(filepath.Join(dir, "none"), "pi-ci")
	require.NoError(t, err)
	assert.False(t, has)
	assert.Equal(t, 100000, start)
}
