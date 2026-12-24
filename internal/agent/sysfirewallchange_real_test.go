package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// These run the firewall changes against the real tool, inside a throw-away
// container that has it installed, sshd running and (for ufw and nftables) no
// other firewall: PI_FW_REAL=1 and PI_FW_TOOL=ufw|firewalld|nftables.

func realFirewallSetup(t *testing.T, tool string) (*changes, sysEnv) {
	t.Helper()
	if os.Getenv("PI_FW_REAL") != "1" || os.Getenv("PI_FW_TOOL") != tool {
		t.Skip("runs only inside a container with " + tool + " (PI_FW_REAL=1 PI_FW_TOOL=" + tool + ")")
	}
	SetAgentPort(9091)
	return newChanges(t), realSysEnv()
}

func realCtx(addr string) context.Context {
	return context.WithValue(context.Background(), peerAddrKey, addr)
}

func shell(t *testing.T, script string) string {
	t.Helper()
	out, _ := exec.Command("sh", "-c", script).CombinedOutput()
	return string(out)
}

func waitRealReverted(t *testing.T, c *changes, e sysEnv, id string) {
	t.Helper()
	require.Eventually(t, func() bool { g, _ := c.get(e, id); return g != nil && g.State == changeReverted }, 20*time.Second, 100*time.Millisecond)
}

func TestRealFirewallChangeUFW(t *testing.T) {
	c, e := realFirewallSetup(t, "ufw")
	ctx := realCtx("192.0.2.5:41000")

	// ufw is off: turning it on keeps SSH and the agent reachable.
	plan, err := c.plan(ctx, e, fwChange("enable", "", "", ""))
	require.NoError(t, err)
	require.Empty(t, plan.Refused, strings.Join(plan.Steps, "\n"))
	t.Logf("kept open: %v", plan.KeptOpen)
	st, err := c.apply(ctx, e, fwChange("enable", "", "", ""), 2)
	require.NoError(t, err)
	status := shell(t, "ufw status verbose")
	t.Log(status)
	assert.Contains(t, status, "Status: active")
	assert.Regexp(t, `22/tcp\s+ALLOW IN`, status)
	assert.Regexp(t, `9091/tcp\s+ALLOW IN`, status)
	// Not confirmed: back to off, and the allows it added are gone.
	waitRealReverted(t, c, e, st.ChangeId)
	status = shell(t, "ufw status verbose")
	assert.Contains(t, status, "inactive")

	// Turn it on and keep it.
	st, err = c.apply(ctx, e, fwChange("enable", "", "", ""), 120)
	require.NoError(t, err)
	_, err = c.confirmFrom(ctx, e, st.ChangeId)
	assert.Equal(t, codes.FailedPrecondition, code(err), "the connection that applied it may not confirm")
	_, err = c.confirmFrom(realCtx("192.0.2.5:41999"), e, st.ChangeId)
	require.NoError(t, err)

	// What blocks SSH or the agent is refused, with the real listener found.
	for _, port := range []string{"22", "9091"} {
		p, err := c.plan(ctx, e, fwChange("deny", port, "tcp", ""))
		require.NoError(t, err)
		assert.Contains(t, p.Refused, "not made from here", port)
	}
	p, err := c.plan(ctx, e, fwChange("remove", "22", "tcp", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "would no longer be reachable")

	// An ordinary rule is made, then rolled back when nobody confirms; deleting it twice is no error.
	st, err = c.apply(ctx, e, fwChange("allow", "8080", "tcp", "198.51.100.0/24"), 2)
	require.NoError(t, err)
	assert.Regexp(t, `8080/tcp\s+ALLOW`, shell(t, "ufw status"))
	waitRealReverted(t, c, e, st.ChangeId)
	assert.NotContains(t, shell(t, "ufw status"), "8080")
	for i := 0; i < 2; i++ {
		assert.NotContains(t, shell(t, "ufw --force delete allow proto tcp from 198.51.100.0/24 to any port 8080; echo rc=$?"), "rc=1")
	}

	// A deny rule goes in front of an allow for the same port.
	require.NoError(t, exec.Command("ufw", "allow", "8081/tcp").Run())
	st, err = c.apply(ctx, e, fwChange("deny", "8081", "tcp", ""), 120)
	require.NoError(t, err)
	status = shell(t, "ufw status numbered")
	t.Log(status)
	assert.Regexp(t, `(?s)\[ 1\] 8081/tcp\s+DENY IN`, status)
	_, err = c.confirmFrom(realCtx("192.0.2.5:42000"), e, st.ChangeId)
	require.NoError(t, err)

	// A rollback gives back the exact order: a deny for one address sits ahead of the allow for everyone.
	require.NoError(t, exec.Command("ufw", "insert", "1", "deny", "from", "10.0.0.5", "to", "any", "port", "8090", "proto", "tcp").Run())
	require.NoError(t, exec.Command("ufw", "allow", "8090/tcp").Run())
	require.NoError(t, exec.Command("ufw", "allow", "8091/tcp", "comment", "web").Run())
	beforeAdded, beforeNumbered := shell(t, "ufw show added"), shell(t, "ufw status numbered")
	st, err = c.apply(ctx, e, fwChange("remove", "8090", "tcp", ""), 2)
	require.NoError(t, err)
	assert.NotContains(t, shell(t, "ufw status"), "8090/tcp                   ALLOW")
	waitRealReverted(t, c, e, st.ChangeId)
	assert.Equal(t, beforeAdded, shell(t, "ufw show added"), "the same rules in the same order")
	assert.Equal(t, beforeNumbered, shell(t, "ufw status numbered"))
	assert.Contains(t, shell(t, "iptables -S ufw-user-input"), "--dport 8090", "and in the kernel")

	// A rule made by hand with a comment is the rule: allowing it again is refused, and it is not touched.
	p, err = c.plan(ctx, e, fwChange("allow", "8091", "tcp", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "already there")
	assert.Contains(t, shell(t, "ufw show added"), "ufw allow 8091/tcp comment 'web'")

	// A change that fails part way is rolled back to the same rules, order and comments included.
	_, err = c.apply(ctx, e, fwChange("allow", "8092", "tcp", "not-an-address"), 2)
	require.Error(t, err)
	assert.Equal(t, beforeAdded, shell(t, "ufw show added"))

	// The view now says protected.
	r := collectFirewall(ctx, e)
	assert.Equal(t, "protected", r.Verdict, strings.Join(r.Warnings, "\n"))
}

func TestRealFirewallChangeNftables(t *testing.T) {
	c, e := realFirewallSetup(t, "nftables")
	ctx := realCtx("192.0.2.5:41000")

	// No firewall at all: a deny goes into a table of its own; an allow has nothing to allow.
	p, err := c.plan(ctx, e, fwChange("allow", "8080", "tcp", ""))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refused)

	nftChange := func(action, port, source string) *pb.SystemChange {
		ch := fwChange(action, port, "tcp", source)
		ch.FirewallBackend = "nftables"
		return ch
	}
	p, err = c.plan(ctx, e, nftChange("deny", "8080", ""))
	require.NoError(t, err)
	assert.NotEmpty(t, p.Refused, "with nothing filtering the tool in control is not nftables, and nothing is installed or switched")

	// A real nftables firewall: input drops by default and lets SSH and the agent in.
	shell(t, `nft add table inet filter; nft add chain inet filter input '{ type filter hook input priority 0; policy drop; }';
nft add rule inet filter input ct state established,related accept; nft add rule inet filter input iif lo accept;
nft add rule inet filter input tcp dport 22 accept; nft add rule inet filter input tcp dport 9091 accept`)
	p, err = c.plan(ctx, e, nftChange("allow", "8080", "198.51.100.0/24"))
	require.NoError(t, err)
	require.Empty(t, p.Refused, strings.Join(p.Steps, "\n"))
	st, err := c.apply(ctx, e, nftChange("allow", "8080", "198.51.100.0/24"), 2)
	require.NoError(t, err)
	out := shell(t, "nft -a list chain inet filter input")
	t.Log(out)
	assert.Contains(t, out, "ip saddr 198.51.100.0/24 tcp dport 8080 accept")
	assert.Contains(t, out, "pi-agent:"+st.ChangeId)
	waitRealReverted(t, c, e, st.ChangeId)
	assert.NotContains(t, shell(t, "nft list chain inet filter input"), "8080", "the rollback removed only its own rule")
	assert.Contains(t, shell(t, "nft list chain inet filter input"), "dport 22", "and left the rest")

	// A deny on the agent port is refused; another port is blocked, then removed again.
	p, _ = c.plan(ctx, e, nftChange("deny", "9091", ""))
	assert.Contains(t, p.Refused, "not made from here")
	st, err = c.apply(ctx, e, nftChange("deny", "8081", ""), 120)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "nft list chain inet filter input"), "tcp dport 8081 drop")
	_, err = c.confirmFrom(realCtx("192.0.2.5:42000"), e, st.ChangeId)
	require.NoError(t, err)
	st, err = c.apply(ctx, e, nftChange("remove", "8081", ""), 120)
	require.NoError(t, err)
	assert.NotContains(t, shell(t, "nft list chain inet filter input"), "8081")
	_, err = c.confirmFrom(realCtx("192.0.2.5:42001"), e, st.ChangeId)
	require.NoError(t, err)
	// The undo of a removal puts the rule back, and a second run of any undo is harmless.
	out = shell(t, `nft flush ruleset; nft add table inet filter; nft add chain inet filter input '{ type filter hook input priority 0; policy drop; }'; nft add rule inet filter input tcp dport 22 accept; nft add rule inet filter input tcp dport 9091 accept`)
	_ = out
	st, err = c.apply(ctx, e, nftChange("deny", "8082", ""), 2)
	require.NoError(t, err)
	waitRealReverted(t, c, e, st.ChangeId)
	c.mu.Lock()
	undo := append([]undoStep(nil), c.find(st.ChangeId).Undo...)
	c.mu.Unlock()
	for pass := 0; pass < 2; pass++ {
		for i := len(undo) - 1; i >= 0; i-- {
			o, err := exec.Command(undo[i].Argv[0], undo[i].Argv[1:]...).CombinedOutput()
			require.NoError(t, err, "%v: %s", undo[i].Argv, o)
		}
	}

	// With nothing dropping by default but some rule in use, a block gets a table of its own,
	// and the rollback removes the table again.
	shell(t, `nft flush ruleset; nft add table inet filter; nft add chain inet filter input '{ type filter hook input priority 0; policy accept; }'; nft add rule inet filter input tcp dport 23 drop`)
	st, err = c.apply(ctx, e, nftChange("deny", "8083", ""), 2)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "nft list table inet pi_agent"), "tcp dport 8083 drop")
	waitRealReverted(t, c, e, st.ChangeId)
	assert.NotContains(t, shell(t, "nft list tables"), "pi_agent")
	assert.Contains(t, shell(t, "nft list chain inet filter input"), "dport 23 drop", "what was there is untouched")

	// Removing a rule made here is checked like any other change: it may not close SSH.
	shell(t, `nft flush ruleset; nft add table inet filter; nft add chain inet filter input '{ type filter hook input priority 0; policy drop; }'; nft add rule inet filter input ct state established,related accept; nft add rule inet filter input iif lo accept; nft add rule inet filter input tcp dport 9091 accept`)
	st, err = c.apply(ctx, e, nftChange("allow", "22", ""), 120)
	require.NoError(t, err)
	_, err = c.confirmFrom(realCtx("192.0.2.5:43000"), e, st.ChangeId)
	require.NoError(t, err)
	p, err = c.plan(ctx, e, nftChange("remove", "22", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "would no longer be reachable", "this rule is all that lets SSH in")
	_, err = c.apply(ctx, e, nftChange("remove", "22", ""), 2)
	require.Error(t, err)
	assert.Contains(t, shell(t, "nft list chain inet filter input"), "dport 22 accept", "nothing was removed")
	// Another rule that still lets SSH in makes the removal fine.
	shell(t, "nft add rule inet filter input tcp dport 22 accept")
	p, err = c.plan(ctx, e, nftChange("remove", "22", ""))
	require.NoError(t, err)
	assert.Empty(t, p.Refused, "another rule still lets SSH in")
}

func TestRealFirewallChangeFirewalld(t *testing.T) {
	c, e := realFirewallSetup(t, "firewalld")
	ctx := realCtx("192.0.2.5:41000")
	fd := func(action, port, source string) *pb.SystemChange {
		ch := fwChange(action, port, "tcp", source)
		ch.FirewallBackend = "firewalld"
		return ch
	}
	p, err := c.plan(ctx, e, fd("allow", "8080", ""))
	require.NoError(t, err)
	require.Empty(t, p.Refused, strings.Join(p.Steps, "\n"))
	st, err := c.apply(ctx, e, fd("allow", "8080", ""), 2)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "firewall-cmd --list-ports"), "8080/tcp")
	assert.Contains(t, shell(t, "firewall-cmd --permanent --list-ports"), "8080/tcp")
	waitRealReverted(t, c, e, st.ChangeId)
	assert.NotContains(t, shell(t, "firewall-cmd --list-ports"), "8080")
	assert.NotContains(t, shell(t, "firewall-cmd --permanent --list-ports"), "8080")

	// A source-limited allow is a rich rule; a deny too. Both are undone, and undoing twice is harmless.
	st, err = c.apply(ctx, e, fd("allow", "8081", "198.51.100.0/24"), 2)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "firewall-cmd --list-rich-rules"), `source address="198.51.100.0/24" port port="8081" protocol="tcp" accept`)
	waitRealReverted(t, c, e, st.ChangeId)
	c.mu.Lock()
	undo := append([]undoStep(nil), c.find(st.ChangeId).Undo...)
	c.mu.Unlock()
	for pass := 0; pass < 2; pass++ {
		for i := len(undo) - 1; i >= 0; i-- {
			o, err := exec.Command(undo[i].Argv[0], undo[i].Argv[1:]...).CombinedOutput()
			require.NoError(t, err, "%v: %s", undo[i].Argv, o)
		}
	}
	assert.NotContains(t, shell(t, "firewall-cmd --list-rich-rules"), "8081")

	// Blocking SSH or the agent is refused.
	for _, port := range []string{"22", "9091"} {
		p, _ := c.plan(ctx, e, fd("deny", port, ""))
		assert.Contains(t, p.Refused, "not made from here", port)
	}
	// Removing the only thing that lets SSH in is refused.
	p, _ = c.plan(ctx, e, fd("remove", "22", ""))
	t.Logf("remove ssh: %q", p.Refused)
	assert.NotEmpty(t, p.Refused)
	st, err = c.apply(ctx, e, fd("deny", "8082", ""), 120)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "firewall-cmd --list-rich-rules"), `port port="8082" protocol="tcp" drop`)
	_, err = c.confirmFrom(realCtx("192.0.2.5:42000"), e, st.ChangeId)
	require.NoError(t, err)

	// A rule that is already there is not undone as if this change had made it: a failed allow
	// for a port that was open must leave it open.
	shell(t, "firewall-cmd --add-port=8085/tcp; firewall-cmd --permanent --add-port=8085/tcp")
	p, err = c.plan(ctx, e, fd("allow", "8085", ""))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "already there")
	_, err = c.apply(ctx, e, fd("allow", "8085", ""), 2)
	require.Error(t, err)
	assert.Contains(t, shell(t, "firewall-cmd --list-ports"), "8085/tcp")
	assert.Contains(t, shell(t, "firewall-cmd --permanent --list-ports"), "8085/tcp")
	// Open only now, not after a reload: only the saved side is added, and only that is rolled back.
	shell(t, "firewall-cmd --permanent --remove-port=8085/tcp")
	st, err = c.apply(ctx, e, fd("allow", "8085", ""), 2)
	require.NoError(t, err)
	assert.Contains(t, shell(t, "firewall-cmd --permanent --list-ports"), "8085/tcp")
	waitRealReverted(t, c, e, st.ChangeId)
	assert.NotContains(t, shell(t, "firewall-cmd --permanent --list-ports"), "8085/tcp")
	assert.Contains(t, shell(t, "firewall-cmd --list-ports"), "8085/tcp", "the open port the node had is still open")
	// Same for SSH itself: the port is open already, so asking again must never close it.
	shell(t, "firewall-cmd --add-port=22/tcp; firewall-cmd --permanent --add-port=22/tcp")
	p, _ = c.plan(ctx, e, fd("allow", "22", ""))
	assert.Contains(t, p.Refused, "already there")
}
