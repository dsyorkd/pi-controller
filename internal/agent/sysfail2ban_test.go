package agent

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// f2bNode is a node whose fail2ban-client keeps one jail's banned list.
type f2bNode struct {
	sysEnv
	mu     sync.Mutex
	banned map[string]bool
	cmds   []string
}

func newF2B(t *testing.T, banned ...string) *f2bNode {
	t.Helper()
	n := &f2bNode{banned: map[string]bool{}}
	for _, b := range banned {
		n.banned[b] = true
	}
	n.sysEnv = fakeEnv(t, []string{"fail2ban-client", "systemctl", "ip"}, nil)
	writeFile(t, n.fs.root, "proc/net/route", "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\neth0\t00000000\t0100A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n")
	writeFile(t, n.fs.root, "etc/resolv.conf", "nameserver 192.168.0.53\n")
	n.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		n.cmds = append(n.cmds, key)
		switch {
		case key == "systemctl is-active fail2ban":
			return []byte("active\n"), nil
		case name == "ip":
			return []byte("2: eth0    inet 192.168.0.10/24 brd 192.168.0.255 scope global eth0\n2: eth0    inet6 fd00::10/64 scope global\n"), nil
		case key == "fail2ban-client status":
			return []byte("Status\n|- Number of jail:\t1\n`- Jail list:\tsshd\n"), nil
		case key == "fail2ban-client status sshd":
			var ips []string
			for ip := range n.banned {
				ips = append(ips, ip)
			}
			sort.Strings(ips)
			return []byte("Status for the jail: sshd\n|- Filter\n|  |- Currently failed:\t0\n`- Actions\n   |- Currently banned:\t" + "1" + "\n   |- Total banned:\t7\n   `- Banned IP list:\t" + strings.Join(ips, " ") + "\n"), nil
		case name == "fail2ban-client" && len(args) == 4 && args[0] == "set" && args[1] == "sshd":
			switch args[2] {
			case "banip":
				n.banned[args[3]] = true
			case "unbanip":
				delete(n.banned, args[3])
			}
			return []byte("1\n"), nil
		}
		return nil, os.ErrNotExist
	}
	return n
}

func f2bReq(action, jail, ip string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "security", SecurityAction: action, SecurityJail: jail, SecurityIp: ip}
}

func TestTheViewListsWhoIsBannedInEachJail(t *testing.T) {
	n := newF2B(t, "203.0.113.7", "2001:db8::9")
	f := securityFail2ban(context.Background(), n.sysEnv)
	require.Len(t, f.Jails, 1)
	assert.ElementsMatch(t, []string{"203.0.113.7", "2001:db8::9"}, f.Jails[0].BannedIps)
}

func TestUnbanLetsOneAddressBackInAndTheRollbackBansItAgain(t *testing.T) {
	n := newF2B(t, "203.0.113.7", "198.51.100.4")
	p, err := securityChange{}.plan(context.Background(), n.sysEnv, f2bReq(secF2BUnban, "sshd", "203.0.113.7"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "banned in sshd", p.Before)
	assert.Equal(t, "not banned in sshd", p.After)

	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, f2bReq(secF2BUnban, "sshd", "203.0.113.7"), 1)
	require.NoError(t, err)
	assert.False(t, n.banned["203.0.113.7"])
	assert.True(t, n.banned["198.51.100.4"], "the other address stays banned")
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.True(t, n.banned["203.0.113.7"], "not confirmed: banned again")
}

func TestBanAddsOneAddressAndTheRollbackLiftsIt(t *testing.T) {
	n := newF2B(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, f2bReq(secF2BBan, "sshd", "203.0.113.50"), 1)
	require.NoError(t, err)
	assert.True(t, n.banned["203.0.113.50"])
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.False(t, n.banned["203.0.113.50"])
}

func TestBanRefusesTheAddressesTheNodeNeedsToHearFrom(t *testing.T) {
	ctx := fromController(context.Background(), "203.0.113.99")
	for addr, why := range map[string]string{
		"203.0.113.99":        "controller is calling from",
		"192.168.0.10":        "own addresses",
		"fd00::10":            "own addresses",
		"127.0.0.1":           "loopback",
		"192.168.0.1":         "default gateway",
		"192.168.0.53":        "DNS servers",
		"::ffff:192.168.0.10": "own addresses",
	} {
		n := newF2B(t)
		p, err := securityChange{}.plan(ctx, n.sysEnv, f2bReq(secF2BBan, "sshd", addr))
		require.NoError(t, err, addr)
		assert.Contains(t, p.Refused, why, addr)
		_, err = newChanges(t).apply(ctx, n.sysEnv, f2bReq(secF2BBan, "sshd", addr), 60)
		assert.Error(t, err, addr)
		assert.Empty(t, n.banned, addr)
	}
	// K3s peers.
	n := newF2B(t)
	writeFile(t, n.fs.root, "etc/rancher/k3s/config.yaml", "node-ip: 10.9.0.4\n")
	p, _ := securityChange{}.plan(ctx, n.sysEnv, f2bReq(secF2BBan, "sshd", "10.9.0.4"))
	assert.Contains(t, p.Refused, "K3s")
	// Letting an address back in is never refused for being one of those.
	n = newF2B(t, "192.168.0.53")
	p, _ = securityChange{}.plan(ctx, n.sysEnv, f2bReq(secF2BUnban, "sshd", "192.168.0.53"))
	assert.Empty(t, p.Refused)
}

func TestFail2banChangesRefuseWhatIsNotSo(t *testing.T) {
	n := newF2B(t, "203.0.113.7")
	for name, c := range map[string]*pb.SystemChange{
		"already banned": f2bReq(secF2BBan, "sshd", "203.0.113.7"),
		"not banned":     f2bReq(secF2BUnban, "sshd", "203.0.113.8"),
		"no such jail":   f2bReq(secF2BBan, "nginx", "203.0.113.8"),
	} {
		p, err := securityChange{}.plan(context.Background(), n.sysEnv, c)
		require.NoError(t, err, name)
		assert.NotEmpty(t, p.Refused, name)
		_, err = newChanges(t).apply(context.Background(), n.sysEnv, c, 60)
		assert.Error(t, err, name)
	}
	for name, c := range map[string]*pb.SystemChange{
		"a range":             f2bReq(secF2BBan, "sshd", "203.0.113.0/24"),
		"a name":              f2bReq(secF2BBan, "sshd", "example.com"),
		"unspecified":         f2bReq(secF2BBan, "sshd", "0.0.0.0"),
		"multicast":           f2bReq(secF2BBan, "sshd", "224.0.0.1"),
		"a jail with a space": f2bReq(secF2BBan, "sshd; rm", "203.0.113.8"),
		"empty":               f2bReq(secF2BBan, "sshd", ""),
	} {
		_, err := securityChange{}.plan(context.Background(), n.sysEnv, c)
		assert.Error(t, err, name)
	}
	assert.NotContains(t, strings.Join(n.cmds, "\n"), "banip 203.0.113.8")

	// Not installed or not running.
	e := fakeEnv(t, []string{"systemctl"}, nil)
	p, err := securityChange{}.plan(context.Background(), e, f2bReq(secF2BBan, "sshd", "203.0.113.8"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not installed")
}

func TestTheViewSaysWhenItListsOnlyTheFirstHundredBans(t *testing.T) {
	var ips []string
	for i := 1; i <= 120; i++ {
		ips = append(ips, "198.51.100."+strconv.Itoa(i))
	}
	n := newF2B(t, ips...)
	f := securityFail2ban(context.Background(), n.sysEnv)
	require.Len(t, f.Jails, 1)
	assert.Len(t, f.Jails[0].BannedIps, 100)
	assert.True(t, f.Jails[0].BannedTruncated)
	// The change itself is checked against the full list.
	c := newChanges(t)
	_, err := c.apply(context.Background(), n.sysEnv, f2bReq(secF2BBan, "sshd", "203.0.113.50"), 60)
	require.NoError(t, err)
	assert.True(t, n.banned["203.0.113.50"])
	assert.NoError(t, f2bVerify(context.Background(), n.sysEnv, f2bReq(secF2BBan, "sshd", "203.0.113.50")))
}
