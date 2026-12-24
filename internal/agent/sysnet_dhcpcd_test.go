package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const piDhcpcd = `# A sample configuration for dhcpcd.
hostname
clientid
persistent
option rapid_commit
option domain_name_servers, domain_name, domain_search
option classless_static_routes
option interface_mtu
require dhcp_server_identifier
slaac private

# the wired port
interface eth0
    # fixed on purpose
    static ip_address=192.168.4.9/24
    static routers=192.168.4.1
    static domain_name_servers=192.168.4.1

interface wlan0
static ip_address=10.9.0.5/24
`

func dhcpcdNode(t *testing.T, body string) *bkNode {
	n := newBK(t, "dhcpcd")
	n.put(t, "/etc/dhcpcd.conf", body)
	n.canned["systemctl is-active dhcpcd"] = "active\n"
	return n
}

func TestDhcpcdEditsOnlyTheBlockAndPutsTheWholeFileBack(t *testing.T) {
	n := dhcpcdNode(t, piDhcpcd)
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "static 192.168.4.9/24 via 192.168.4.1", p.Before)

	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 1)
	require.NoError(t, err)
	want := strings.Replace(piDhcpcd, "    static ip_address=192.168.4.9/24\n    static routers=192.168.4.1\n", "", 1)
	want = strings.Replace(want, "interface eth0\n", "interface eth0\n    static ip_address=10.1.0.50/24\n    static routers=10.1.0.1\n", 1)
	assert.Equal(t, want, n.read("/etc/dhcpcd.conf"), "only the address and router lines changed; the DNS line, comments, the other interface and the global options are as they were")
	assert.Contains(t, n.ran(), "dhcpcd -n eth0")

	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, piDhcpcd, n.read("/etc/dhcpcd.conf"), "the whole file is back byte for byte")
	assert.GreaterOrEqual(t, strings.Count(n.ran(), "dhcpcd -n eth0"), 2, "dhcpcd reads the old file again after the roll back")
}

func TestDhcpcdMovesBetweenStaticAndDhcp(t *testing.T) {
	n := dhcpcdNode(t, piDhcpcd)
	n.ipOut = "2: eth0    inet 192.168.4.77/24 scope global eth0\n"
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "dhcp", "", ""), 60)
	require.NoError(t, err)
	got := n.read("/etc/dhcpcd.conf")
	assert.Contains(t, got, "interface eth0\n    # fixed on purpose\n    static domain_name_servers=192.168.4.1\n")
	assert.NotContains(t, got, "192.168.4.9/24")
	assert.Contains(t, got, "interface wlan0\nstatic ip_address=10.9.0.5/24", "the other interface is untouched")

	// An interface with no block of its own is on DHCP; a fixed address adds one at the end.
	n2 := dhcpcdNode(t, piDhcpcd)
	n2.ipOut = "3: eth1    inet 10.1.0.50/24 scope global eth1\n"
	_, err = newChanges(t).apply(context.Background(), n2.sysEnv, netReq("eth1", "static", "10.1.0.50/24", "10.1.0.1"), 60)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimRight(piDhcpcd, "\n")+"\n\ninterface eth1\nstatic ip_address=10.1.0.50/24\nstatic routers=10.1.0.1\n", n2.read("/etc/dhcpcd.conf"))
}

func TestDhcpcdIsPickedOnlyWhenItRunsAndRefusesWhatItCannotReadWithCertainty(t *testing.T) {
	n := dhcpcdNode(t, piDhcpcd)
	delete(n.canned, "systemctl is-active dhcpcd")
	assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "dhcpcd", "not running: the node is told what is supported")

	for name, body := range map[string]string{
		"an option it does not know":    "interface eth0\nstatic ip_address=192.168.4.9/24\nfallback static_eth0\n",
		"a hook":                        "interface eth0\nstatic ip_address=192.168.4.9/24\nnohook resolv.conf\n",
		"two blocks":                    "interface eth0\nstatic ip_address=192.168.4.9/24\ninterface eth0\nmetric 100\n",
		"a wildcard block":              "interface eth*\nmetric 200\n",
		"a global static":               "static ip_address=192.168.4.9/24\n",
		"denied":                        "denyinterfaces eth0\ninterface eth0\nstatic ip_address=192.168.4.9/24\n",
		"not in allowinterfaces":        "allowinterfaces wlan*\ninterface eth0\nstatic ip_address=192.168.4.9/24\n",
		"a missing prefix":              "interface eth0\nstatic ip_address=192.168.4.9\n",
		"two addresses":                 "interface eth0\nstatic ip_address=192.168.4.9/24 192.168.4.10/24\n",
		"two routers":                   "interface eth0\nstatic ip_address=192.168.4.9/24\nstatic routers=192.168.4.1 192.168.4.2\n",
		"an empty interface line":       "interface\n",
		"an unknown static option name": "interface eth0\nstatic ip_address=192.168.4.9/24\nstatic mtu=1400\n",
	} {
		n := dhcpcdNode(t, body)
		got := n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1")
		assert.NotEmpty(t, got, name)
		_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
		assert.Error(t, err, name)
		assert.Equal(t, body, n.read("/etc/dhcpcd.conf"), name+": nothing was written")
		assert.NotContains(t, n.ran(), "dhcpcd -n", name)
	}
}

func TestDhcpcdMakesNoChangeOnANetworkBootedNodeOrWhenIfupdownAlsoHoldsTheInterface(t *testing.T) {
	n := dhcpcdNode(t, piDhcpcd)
	n.put(t, "/proc/self/mounts", "10.0.0.1:/srv/root / nfs rw 0 0\n")
	assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "boots from the network")

	m := newBK(t, "dhcpcd", "ifup", "ifdown")
	m.put(t, "/etc/dhcpcd.conf", piDhcpcd)
	m.canned["systemctl is-active dhcpcd"] = "active\n"
	m.put(t, "/etc/network/interfaces", "auto eth0\niface eth0 inet dhcp\n")
	assert.Contains(t, m.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "also set up by ifupdown")
	assert.Equal(t, piDhcpcd, m.read("/etc/dhcpcd.conf"))
}

func TestDhcpcdDoesNotEditALinkedFile(t *testing.T) {
	n := dhcpcdNode(t, piDhcpcd)
	n.put(t, "/etc/real-dhcpcd.conf", piDhcpcd)
	require.NoError(t, osSymlink(n.fs.path("/etc/real-dhcpcd.conf"), n.fs.path("/etc/dhcpcd.conf")))
	assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "link")
}
