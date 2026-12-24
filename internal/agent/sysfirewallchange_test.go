package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// ufwSim behaves like ufw closely enough to run a change against: ordered
// rules, first match wins in the listing, deleting a missing rule is not an error.
type ufwSim struct {
	mu     sync.Mutex
	active bool
	rules  []simRule
	ifaces []string
}

type simRule struct{ action, port, proto, src string }

func (u *ufwSim) status() string {
	if !u.active {
		return "Status: inactive\n"
	}
	var b strings.Builder
	b.WriteString("Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing), disabled (routed)\nNew profiles: skip\n\nTo                         Action      From\n--                         ------      ----\n")
	for _, r := range u.rules {
		to := r.port + "/" + r.proto
		from := "Anywhere"
		if r.src != "" {
			from = r.src
		}
		fmt.Fprintf(&b, "%s  %s IN    %s\n", to, strings.ToUpper(r.action), from)
		if r.src == "" {
			fmt.Fprintf(&b, "%s (v6)  %s IN    Anywhere (v6)\n", to, strings.ToUpper(r.action))
		}
	}
	for _, i := range u.ifaces {
		fmt.Fprintf(&b, "Anywhere on %s  ALLOW       Anywhere\n", i)
	}
	return b.String()
}

func parseSimSpec(spec []string) (port, proto, src string) {
	if len(spec) == 1 {
		port, proto, _ = strings.Cut(spec[0], "/")
		return port, proto, ""
	}
	return spec[7], spec[1], spec[3]
}

func (u *ufwSim) run(args []string) ([]byte, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(args) > 0 && args[0] == "--force" {
		args = args[1:]
	}
	switch {
	case len(args) == 2 && args[0] == "show" && args[1] == "added":
		var b strings.Builder
		b.WriteString("Added user rules (see 'ufw status' for running firewall):\n")
		for _, r := range u.rules {
			if r.src == "" {
				fmt.Fprintf(&b, "ufw %s %s/%s\n", r.action, r.port, r.proto)
			} else {
				fmt.Fprintf(&b, "ufw %s from %s to any port %s proto %s\n", r.action, r.src, r.port, r.proto)
			}
		}
		return []byte(b.String()), true
	case len(args) >= 2 && args[0] == "status":
		return []byte(u.status()), true
	case len(args) == 1 && args[0] == "enable":
		u.active = true
	case len(args) == 1 && args[0] == "disable":
		u.active = false
	case len(args) >= 2 && args[0] == "insert" && len(u.rules)+len(u.ifaces) == 0:
		return []byte("ERROR: Invalid position '1'"), true // as the real one does while it has no rules
	case len(args) >= 4 && args[0] == "insert" && args[2] == "allow" && args[3] == "in":
		u.ifaces = append(u.ifaces, args[5])
	case len(args) >= 4 && args[0] == "delete" && args[1] == "allow" && args[2] == "in":
		u.ifaces = removeStr(u.ifaces, args[4])
	case len(args) >= 4 && args[0] == "insert":
		p, pr, s := parseSimSpec(args[3:])
		for _, r := range u.rules {
			if r.port == p && r.proto == pr && r.src == s {
				return []byte("Skipping inserting existing rule\n"), true // real ufw does, whatever the action
			}
		}
		u.rules = append([]simRule{{args[2], p, pr, s}}, u.rules...)
	case len(args) >= 2 && (args[0] == "allow" || args[0] == "deny"):
		p, pr, s := parseSimSpec(args[1:])
		for i, r := range u.rules {
			if r.port == p && r.proto == pr && r.src == s {
				u.rules[i].action = args[0] // the same traffic: ufw flips the rule where it stands
				return nil, true
			}
		}
		u.rules = append(u.rules, simRule{args[0], p, pr, s})
	case len(args) >= 3 && args[0] == "delete":
		p, pr, s := parseSimSpec(args[2:])
		for i, r := range u.rules {
			if r == (simRule{args[1], p, pr, s}) {
				u.rules = append(u.rules[:i:i], u.rules[i+1:]...)
				break
			}
		} // a rule that is not there is not an error
	default:
		return []byte("ERROR: unknown"), true
	}
	return nil, true
}

func removeStr(l []string, s string) []string {
	var out []string
	for _, x := range l {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

const ssFirewallListen = `tcp   LISTEN 0      128          0.0.0.0:22         0.0.0.0:*    users:(("sshd",pid=812,fd=3))
tcp   LISTEN 0      4096       0.0.0.0:9091       0.0.0.0:*    users:(("pi-agent",pid=900,fd=7))
tcp   LISTEN 0      4096       127.0.0.53%lo:53     0.0.0.0:*    users:(("systemd-resolve",pid=500,fd=14))
`

const ssSessions = `ESTAB 0 0 192.168.4.20:2222 192.168.4.5:50122 users:(("sshd",pid=1200,fd=4))
`

const before4 = "-A ufw-before-input -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A ufw-before-input -p udp --sport 67 --dport 68 -j ACCEPT\n"
const before6 = "-A ufw6-before-input -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A ufw6-before-input -p icmpv6 --icmpv6-type neighbor-solicitation -j ACCEPT\n-A ufw6-before-input -p icmpv6 --icmpv6-type router-advertisement -j ACCEPT\n"

type fwEnvT struct {
	*changeEnv
	ufw *ufwSim
	ss  string
	// a connection that fails to read: set to make the firewall unreadable
	ufwBroken bool
}

func newFirewallEnv(t *testing.T, active bool) *fwEnvT {
	t.Helper()
	fe := &fwEnvT{changeEnv: newChangeEnv(t, "ufw", "ss"), ufw: &ufwSim{active: active}, ss: ssFirewallListen}
	if active {
		fe.ufw.rules = []simRule{{"allow", "22", "tcp", ""}, {"allow", "9091", "tcp", ""}}
	}
	writeFile(t, fe.fs.root, "proc/net/ip_tables_names", "filter\n")
	writeFile(t, fe.fs.root, "etc/default/ufw", "IPV6=yes\nDEFAULT_INPUT_POLICY=\"DROP\"\n")
	writeFile(t, fe.fs.root, "etc/ufw/before.rules", before4)
	writeFile(t, fe.fs.root, "etc/ufw/before6.rules", before6)
	writeFile(t, fe.fs.root, "proc/self/mounts", "/dev/mmcblk0p2 / ext4 rw 0 0\n")
	inner := fe.run
	fe.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		_, _ = inner(ctx, name, args...) // records it
		switch name {
		case "ufw":
			if fe.ufwBroken {
				return nil, errors.New("exit 1")
			}
			out, _ := fe.ufw.run(args)
			if strings.HasPrefix(string(out), "ERROR") {
				return out, errors.New("exit 1")
			}
			return out, nil
		case "ss":
			if len(args) > 1 && args[1] == "-tnp" {
				return []byte(ssSessions), nil
			}
			return []byte(fe.ss), nil
		}
		return nil, nil
	}
	return fe
}

func waitReverted(t *testing.T, c *changes, fe *fwEnvT, id string) {
	t.Helper()
	require.Eventually(t, func() bool { g, _ := c.get(fe.sysEnv, id); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
}

func fwChange(action, port, proto, source string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "firewall", FirewallAction: action, FirewallPort: port, FirewallProtocol: proto, FirewallSource: source, FirewallBackend: "ufw"}
}

func (fe *fwEnvT) rules() []simRule {
	fe.ufw.mu.Lock()
	defer fe.ufw.mu.Unlock()
	return append([]simRule(nil), fe.ufw.rules...)
}

func TestAllowAPortThenRollBackWhenNotConfirmed(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	ctx := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000")
	plan, err := c.plan(ctx, fe.sysEnv, fwChange("allow", "8080", "tcp", ""))
	require.NoError(t, err)
	assert.Empty(t, plan.Refused)
	assert.Contains(t, strings.Join(plan.Steps, "\n"), "ufw allow 8080/tcp")
	assert.Contains(t, strings.Join(plan.KeptOpen, "\n"), "22/tcp (SSH)")
	assert.Contains(t, strings.Join(plan.KeptOpen, "\n"), "9091/tcp (this agent)")
	assert.Contains(t, strings.Join(plan.KeptOpen, "\n"), "2222/tcp (an open SSH session)")
	assert.NotContains(t, strings.Join(fe.commands(), "\n"), "ufw allow", "a plan changes nothing")

	st, err := c.apply(ctx, fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 1)
	require.NoError(t, err)
	assert.Equal(t, changePending, st.State)
	assert.Contains(t, fe.rules(), simRule{"allow", "8080", "tcp", ""})

	// Nobody confirms: the node rolls it back by itself.
	waitReverted(t, c, fe, st.ChangeId)
	assert.NotContains(t, fe.rules(), simRule{"allow", "8080", "tcp", ""})
	assert.Len(t, fe.rules(), 2)
}

func TestTheUndoStepsAreSafeToRunTwice(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	st, err := c.apply(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", "192.168.4.0/24"), 1)
	require.NoError(t, err)
	waitReverted(t, c, fe, st.ChangeId)
	c.mu.Lock()
	rec := c.find(st.ChangeId)
	undo := append([]undoStep(nil), rec.Undo...)
	c.mu.Unlock()
	require.NotEmpty(t, undo)
	for pass := 0; pass < 2; pass++ { // what is already undone is undone again without an error
		for i := len(undo) - 1; i >= 0; i-- {
			out, err := fe.run(context.Background(), undo[i].Argv[0], undo[i].Argv[1:]...)
			require.NoError(t, err, "%v %s", undo[i].Argv, out)
		}
	}
	assert.Len(t, fe.rules(), 2)
}

func TestARuleThatBlocksSSHOrTheAgentIsRefused(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	SetAgentPort(9091)
	for _, tc := range []struct{ port, why string }{{"22", "SSH"}, {"9091", "this agent"}, {"20:30", "SSH"}, {"9000:9100", "this agent"}} {
		p, err := c.plan(context.Background(), fe.sysEnv, fwChange("deny", tc.port, "tcp", ""))
		require.NoError(t, err)
		assert.Contains(t, p.Refused, tc.why, tc.port)
		assert.Contains(t, p.Refused, "not made from here", tc.port)
	}
	// Even a rule limited to one address is refused: the agent cannot know who else uses the port.
	p, _ := c.plan(context.Background(), fe.sysEnv, fwChange("deny", "22", "tcp", "10.0.0.9"))
	assert.NotEmpty(t, p.Refused)
	// Another protocol on the same number is not the same port.
	p, _ = c.plan(context.Background(), fe.sysEnv, fwChange("deny", "22", "udp", ""))
	assert.Empty(t, p.Refused)
	_, err := c.apply(context.Background(), fe.sysEnv, fwChange("deny", "22", "tcp", ""), 30)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Len(t, fe.rules(), 2, "nothing was changed")
}

func TestRemovingTheOnlyRuleThatLetsSSHInIsRefused(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	p, err := c.plan(context.Background(), fe.sysEnv, fwChange("remove", "22", "tcp", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "would no longer be reachable")
	assert.Contains(t, p.Refused, "SSH")
	// A rule nothing depends on can go.
	_, err = c.apply(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 30)
	require.NoError(t, err)
}

func TestRemovingARuleIsFineWhenAnotherOneStillLetsItIn(t *testing.T) {
	fe := newFirewallEnv(t, true)
	fe.ufw.rules = append(fe.ufw.rules, simRule{"allow", "8000:8100", "tcp", ""}, simRule{"allow", "8080", "tcp", ""})
	c := newChanges(t)
	p, err := c.plan(context.Background(), fe.sysEnv, fwChange("remove", "8080", "tcp", ""))
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
}

func TestTurningUfwOnAllowsWhatTheNodeNeedsFirst(t *testing.T) {
	fe := newFirewallEnv(t, false)
	c := newChanges(t)
	ctx := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000")
	plan, err := c.plan(ctx, fe.sysEnv, fwChange("enable", "", "", ""))
	require.NoError(t, err)
	require.Empty(t, plan.Refused)
	steps := strings.Join(plan.Steps, "\n")
	assert.Contains(t, steps, "ufw allow 22/tcp", "the first rule has no position 1 to go before")
	assert.Contains(t, steps, "ufw insert 1 allow 9091/tcp")
	assert.True(t, strings.Index(steps, "9091/tcp") < strings.Index(steps, "ufw --force enable"), "the allows come before the switch")
	st, err := c.apply(ctx, fe.sysEnv, fwChange("enable", "", "", ""), 1)
	require.NoError(t, err)
	assert.True(t, fe.ufw.active)
	assert.Contains(t, fe.rules(), simRule{"allow", "22", "tcp", ""})
	// Not confirmed: it goes back to off, and the rules it added go too.
	waitReverted(t, c, fe, st.ChangeId)
	assert.False(t, fe.ufw.active)
	assert.Empty(t, fe.rules())
}

func TestTurningUfwOnIsRefusedWhenWhatItLetsThroughFirstIsGone(t *testing.T) {
	fe := newFirewallEnv(t, false)
	writeFile(t, fe.fs.root, "etc/ufw/before6.rules", "-A ufw6-before-input -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n")
	c := newChanges(t)
	p, err := c.plan(context.Background(), fe.sysEnv, fwChange("enable", "", "", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "ICMPv6")
	writeFile(t, fe.fs.root, "etc/ufw/before6.rules", before6)
	writeFile(t, fe.fs.root, "etc/ufw/before.rules", "# stripped\n")
	p, _ = c.plan(context.Background(), fe.sysEnv, fwChange("enable", "", "", ""))
	assert.Contains(t, p.Refused, "replies to existing connections")
}

func TestTurningUfwOnWithIPv6OffIsRefusedWhenTheNodeIsReachedOverIPv6(t *testing.T) {
	fe := newFirewallEnv(t, false)
	writeFile(t, fe.fs.root, "etc/default/ufw", "IPV6=no\nDEFAULT_INPUT_POLICY=\"DROP\"\n")
	c := newChanges(t)
	v6 := context.WithValue(context.Background(), peerAddrKey, "[2001:db8::5]:41000")
	p, _ := c.plan(v6, fe.sysEnv, fwChange("enable", "", "", ""))
	assert.Contains(t, p.Refused, "reached over IPv6")
	v4 := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000")
	p, _ = c.plan(v4, fe.sysEnv, fwChange("enable", "", "", ""))
	assert.Empty(t, p.Refused, "nothing reaches it over IPv6, so IPv6 being dropped cuts nothing off")
}

func TestAFirewallThatCannotBeReadIsNeverChanged(t *testing.T) {
	fe := newFirewallEnv(t, true)
	fe.ufwBroken = true
	c := newChanges(t)
	p, err := c.plan(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refused)
	fe.ufwBroken = false
	fe.ss = ""
	p, _ = c.plan(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""))
	assert.NotEmpty(t, p.Refused, "with nothing known to listen, what must stay open cannot be worked out")
}

func TestANodeThatBootsFromTheNetworkNeedsTheExtraYes(t *testing.T) {
	fe := newFirewallEnv(t, true)
	writeFile(t, fe.fs.root, "proc/self/mounts", "10.0.0.2:/export/pi4 / nfs4 rw 0 0\n")
	c := newChanges(t)
	p, _ := c.plan(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""))
	assert.Contains(t, p.Refused, "boots from the network")
	ch := fwChange("allow", "8080", "tcp", "")
	ch.AllowNetboot = true
	p, _ = c.plan(context.Background(), fe.sysEnv, ch)
	assert.Empty(t, p.Refused)
}

func TestTheToolInControlIsNeverSwitched(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	ch := fwChange("allow", "8080", "tcp", "")
	ch.FirewallBackend = "firewalld"
	p, _ := c.plan(context.Background(), fe.sysEnv, ch)
	assert.Contains(t, p.Refused, "never installed or switched")
}

func TestOnlyTheConnectionOpenedAfterTheChangeMayConfirmIt(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	old := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000")
	st, err := c.apply(old, fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 30)
	require.NoError(t, err)
	// The connection that applied it may have survived a rule that blocks new ones.
	_, err = c.confirmFrom(old, fe.sysEnv, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "new connection")
	// So may one that only read its state while it waited.
	other := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41002")
	_, err = c.getFrom(other, fe.sysEnv, st.ChangeId)
	require.NoError(t, err)
	_, err = c.confirmFrom(other, fe.sysEnv, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	// A connection nobody used before can.
	fresh := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41009")
	done, err := c.confirmFrom(fresh, fe.sysEnv, st.ChangeId)
	require.NoError(t, err)
	assert.Equal(t, changeDone, done.State)
}

func TestAConnectionThatCannotBeIdentifiedCannotConfirmAFirewallChange(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	st, err := c.apply(context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000"), fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 30)
	require.NoError(t, err)
	_, err = c.confirmFrom(context.Background(), fe.sysEnv, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err))
}

func TestOtherChangesAreConfirmedFromAnyConnection(t *testing.T) {
	ce := newChangeEnv(t)
	writeFile(t, ce.fs.root, "etc/hostname", "pi-04\n")
	writeFile(t, ce.fs.root, "etc/hosts", "127.0.1.1\tpi-04\n")
	c := newChanges(t)
	ctx := context.WithValue(context.Background(), peerAddrKey, "192.168.4.5:41000")
	st, err := c.apply(ctx, ce.sysEnv, hostChange("pi-zero"), 60)
	require.NoError(t, err)
	_, err = c.confirmFrom(ctx, ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
}

func TestAChangeThatTakesTheAgentPortAwayIsCaughtAfterwards(t *testing.T) {
	// verify reads the rules again: if the listing afterwards no longer lets the agent in, the change is rolled back.
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	inner := fe.run
	fe.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := inner(ctx, name, args...)
		if name == "ufw" && len(args) > 0 && args[0] == "allow" { // a tool that does something other than it was asked
			fe.ufw.mu.Lock()
			fe.ufw.rules = append([]simRule{{"deny", "9091", "tcp", ""}}, fe.ufw.rules...)
			fe.ufw.mu.Unlock()
		}
		return out, err
	}
	_, err := c.apply(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 30)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolled back")
	for _, r := range fe.rules() {
		assert.NotEqual(t, "8080", r.port, "the rule was undone")
	}
}

func TestRuleChangesAreOneAtATimeWithTheEngine(t *testing.T) {
	fe := newFirewallEnv(t, true)
	c := newChanges(t)
	_, err := c.apply(context.Background(), fe.sysEnv, fwChange("allow", "8080", "tcp", ""), 30)
	require.NoError(t, err)
	_, err = c.apply(context.Background(), fe.sysEnv, fwChange("allow", "8081", "tcp", ""), 30)
	assert.Equal(t, codes.FailedPrecondition, code(err))
}
