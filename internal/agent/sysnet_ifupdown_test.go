package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const debianIfaces = `# This file describes the network interfaces available on your system
source /etc/network/interfaces.d/*

auto lo
iface lo inet loopback

# the wired port
allow-hotplug eth0
iface eth0 inet static
    # fixed on purpose
    address 192.168.4.9
    netmask 255.255.255.0
    gateway 192.168.4.1
    dns-nameservers 192.168.4.1
iface eth0 inet6 auto

auto eth1
iface eth1 inet dhcp
`

func ifNode(t *testing.T, body string) *bkNode {
	n := newBK(t, "ifup", "ifdown")
	n.put(t, "/etc/network/interfaces", body)
	return n
}

func TestIfupdownEditsOnlyTheStanzaAndPutsTheWholeFileBack(t *testing.T) {
	n := ifNode(t, debianIfaces)
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "static 192.168.4.9/24 via 192.168.4.1", p.Before)

	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 1)
	require.NoError(t, err)
	got := n.read("/etc/network/interfaces")
	want := strings.Replace(debianIfaces, "    address 192.168.4.9\n    netmask 255.255.255.0\n    gateway 192.168.4.1\n", "", 1)
	want = strings.Replace(want, "iface eth0 inet static\n", "iface eth0 inet static\n    address 10.1.0.50\n    netmask 255.255.255.0\n    gateway 10.1.0.1\n", 1)
	assert.Equal(t, want, got, "only the stanza's address lines changed; comments, order and the other interfaces are as they were")
	ran := n.ran()
	assert.Less(t, strings.Index(ran, "ifdown eth0"), strings.Index(ran, "ifup eth0"))

	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, debianIfaces, n.read("/etc/network/interfaces"), "the whole file is back byte for byte")
	assert.Equal(t, 1, strings.Count(ran+n.ran(), "ifdown --force eth0")/1, "taken down as it was before the file went back")
}

func TestIfupdownDhcpToStaticAndBack(t *testing.T) {
	n := ifNode(t, debianIfaces)
	n.ipOut = "3: eth1    inet 10.1.0.50/24 scope global eth1\n"
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth1", "static", "10.1.0.50/24", ""), 60)
	require.NoError(t, err)
	assert.Contains(t, n.read("/etc/network/interfaces"), "iface eth1 inet static\n    address 10.1.0.50\n    netmask 255.255.255.0\n")
	assert.NotContains(t, n.read("/etc/network/interfaces"), "gateway 10.1.0.1")
	c := newChanges(t)
	n2 := ifNode(t, debianIfaces)
	n2.ipOut = "2: eth0    inet 192.168.4.77/24 scope global eth0\n"
	_, err = c.apply(context.Background(), n2.sysEnv, netReq("eth0", "dhcp", "", ""), 60)
	require.NoError(t, err)
	got := n2.read("/etc/network/interfaces")
	assert.Contains(t, got, "iface eth0 inet dhcp\n    # fixed on purpose\n    dns-nameservers 192.168.4.1\niface eth0 inet6 auto")
	assert.NotContains(t, got, "netmask 255.255.255.0\n    gateway")
}

func TestIfupdownFollowsSourceFilesAndEditsTheOneThatHoldsTheStanza(t *testing.T) {
	n := newBK(t, "ifup", "ifdown")
	n.put(t, "/etc/network/interfaces", "source /etc/network/interfaces.d/*\nauto lo\niface lo inet loopback\n")
	n.put(t, "/etc/network/interfaces.d/eth0", "auto eth0\niface eth0 inet dhcp\n")
	n.put(t, "/etc/network/interfaces.d/other", "auto eth5\niface eth5 inet dhcp\n")
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
	require.NoError(t, err)
	assert.Contains(t, n.read("/etc/network/interfaces.d/eth0"), "iface eth0 inet static\n    address 10.1.0.50\n")
	assert.Equal(t, "auto eth5\niface eth5 inet dhcp\n", n.read("/etc/network/interfaces.d/other"))
	assert.Contains(t, n.read("/etc/network/interfaces"), "source /etc/network/interfaces.d/*")
}

func TestIfupdownRefusesWhatItCannotReadWithCertainty(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"mapping":          {map[string]string{"/etc/network/interfaces": "mapping eth0\n  script /bin/x\niface eth0 inet dhcp\n"}, "mapping stanza"},
		"two stanzas":      {map[string]string{"/etc/network/interfaces": "iface eth0 inet dhcp\niface eth0 inet static\n  address 10.0.0.2/24\n"}, "2 `iface eth0 inet` stanzas"},
		"one in a sourced": {map[string]string{"/etc/network/interfaces": "source /etc/network/interfaces.d/*\niface eth0 inet dhcp\n", "/etc/network/interfaces.d/x": "iface eth0 inet dhcp\n"}, "2 `iface eth0 inet` stanzas"},
		"continued line":   {map[string]string{"/etc/network/interfaces": "iface eth0 inet static\n  address 10.0.0.2/24 \\\n  \n"}, "continues on the next line"},
		"a hook":           {map[string]string{"/etc/network/interfaces": "iface eth0 inet dhcp\n  post-up ip route add 10.9.0.0/16 via 10.0.0.1\n"}, "option post-up"},
		"a bridge port":    {map[string]string{"/etc/network/interfaces": "iface eth0 inet manual\n"}, "method \"manual\""},
		"bridge option":    {map[string]string{"/etc/network/interfaces": "iface eth0 inet static\n  address 10.0.0.2/24\n  bridge_ports eth1\n"}, "option bridge_ports"},
		"no stanza":        {map[string]string{"/etc/network/interfaces": "auto lo\niface lo inet loopback\n"}, "has no `iface eth0 inet` stanza"},
		"two addresses":    {map[string]string{"/etc/network/interfaces": "iface eth0 inet static\n  address 10.0.0.2/24\n  address 10.0.0.3/24\n"}, "more than one address"},
		"source outside":   {map[string]string{"/etc/network/interfaces": "source /home/x/*\niface eth0 inet dhcp\n"}, "outside /etc"},
		"source two words": {map[string]string{"/etc/network/interfaces": "source a b\niface eth0 inet dhcp\n"}, "needs exactly one path"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			n := newBK(t, "ifup", "ifdown")
			for p, b := range tc.files {
				n.put(t, p, b)
			}
			assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), tc.want)
			_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
			assert.Error(t, err)
			assert.NotContains(t, n.ran(), "ifdown eth0", "a refused change never touches the interface")
		})
	}
}

func TestIfupdownDoesNotEditALinkedFile(t *testing.T) {
	n := newBK(t, "ifup", "ifdown")
	n.put(t, "/etc/network/real", "iface eth0 inet dhcp\n")
	require.NoError(t, osSymlink(n.fs.root+"/etc/network/real", n.fs.root+"/etc/network/interfaces"))
	assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "is a link")
}

func TestIfupdownIsPickedLastAndNetmasksAreRead(t *testing.T) {
	n := ifNode(t, "iface eth0 inet static\n  address 10.0.0.2\n  netmask 255.255.255.128\n")
	assert.Equal(t, "ifupdown", netBackendFor(context.Background(), n.sysEnv).name())
	v, why := ifupdownBackend{}.target(context.Background(), n.sysEnv, "eth0")
	require.Empty(t, why)
	assert.Equal(t, []string{"10.0.0.2/25"}, v.Addresses)
}

func osSymlink(old, new string) error { _ = os.Remove(new); return os.Symlink(old, new) }

func TestIfupdownMakesNoChangeOnANodeThatBootsFromTheNetwork(t *testing.T) {
	n := ifNode(t, debianIfaces)
	n.put(t, "/proc/self/mounts", "10.0.0.1:/srv/root / nfs rw 0 0\n")
	for _, dev := range []string{"eth0", "eth1"} {
		assert.Contains(t, n.planNet(t, dev, "static", "10.1.0.50/24", "10.1.0.1"), "boots from the network", dev)
	}
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth1", "static", "10.1.0.50/24", ""), 60)
	require.Error(t, err)
	assert.NotContains(t, n.ran(), "ifdown")
	assert.Equal(t, debianIfaces, n.read("/etc/network/interfaces"))
}

func TestIfupdownRefusesWhenSomethingIsBuiltOnTheInterface(t *testing.T) {
	cases := map[string]string{
		"vlan stanza":     "iface eth0 inet dhcp\n\niface eth0.100 inet static\n  address 10.5.0.2/24\n",
		"bridge ports":    "iface eth0 inet dhcp\n\niface br0 inet static\n  address 10.5.0.2/24\n  bridge_ports eth1 eth0\n",
		"bridge dash":     "iface eth0 inet dhcp\n\niface br0 inet manual\n  bridge-ports eth0\n",
		"bond slaves":     "iface eth0 inet dhcp\n\niface bond0 inet manual\n  bond-slaves eth0 eth1\n",
		"bond underscore": "iface eth0 inet dhcp\n\niface bond0 inet manual\n  bond_slaves eth0\n",
		"vlan raw device": "iface eth0 inet dhcp\n\niface v100 inet manual\n  vlan-raw-device eth0\n",
		"vlan raw under":  "iface eth0 inet dhcp\n\niface v100 inet manual\n  vlan_raw_device eth0\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			n := ifNode(t, body)
			assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "built on")
			_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
			assert.Error(t, err)
			assert.NotContains(t, n.ran(), "ifdown")
		})
	}
}

func TestEveryBackendRefusesWhatTheKernelShowsStackedOnTheInterface(t *testing.T) {
	for name, tc := range map[string]struct{ mk func(t *testing.T) *bkNode }{
		"ifupdown": {func(t *testing.T) *bkNode { return ifNode(t, "iface eth0 inet dhcp\n") }},
		"netplan": {func(t *testing.T) *bkNode {
			n := newBK(t, "netplan")
			n.put(t, "/etc/netplan/01.yaml", "network:\n  version: 2\n  ethernets:\n    eth0:\n      dhcp4: true\n")
			return n
		}},
		"networkd": {func(t *testing.T) *bkNode {
			n := newBK(t, "networkctl", "systemctl")
			n.put(t, "/etc/systemd/network/10-eth0.network", "[Match]\nName=eth0\n[Network]\nDHCP=yes\n")
			n.canned["networkctl status --no-pager eth0"] = "Network File: /etc/systemd/network/10-eth0.network\n"
			return n
		}},
	} {
		for kind, setup := range map[string]func(n *bkNode, t *testing.T){
			"upper":  func(n *bkNode, t *testing.T) { n.put(t, "/sys/class/net/eth0/upper_br0", "") },
			"vlan":   func(n *bkNode, t *testing.T) { n.put(t, "/sys/class/net/eth0.100/ifindex", "9") },
			"member": func(n *bkNode, t *testing.T) { n.put(t, "/sys/class/net/eth0/master", "") },
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				n := tc.mk(t)
				setup(n, t)
				why := n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1")
				assert.Regexp(t, "built on|member of", why)
				assert.NotContains(t, n.ran(), "apply")
				assert.NotContains(t, n.ran(), "ifdown")
			})
		}
	}
}

func TestIfupdownRefusesIfupdown2AndAnUnreadableVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(n *bkNode, t *testing.T)
		want  string
	}{
		"version says ifupdown2": {func(n *bkNode, _ *testing.T) { n.canned["ifup --version"] = "ifupdown2:3.0.0-1\n" }, "ifupdown2"},
		"ifreload installed": {func(n *bkNode, _ *testing.T) {
			old := n.has
			n.has = func(b string) bool { return b == "ifreload" || old(b) }
		}, "ifreload"},
		"version unreadable": {func(n *bkNode, _ *testing.T) { n.canned["ifup --version"] = "" }, "could not be read|printed nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			n := ifNode(t, "iface eth0 inet dhcp\n")
			tc.setup(n, t)
			assert.Regexp(t, tc.want, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"))
			_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
			assert.Error(t, err)
			assert.NotContains(t, n.ran(), "ifdown eth0")
		})
	}
}

func TestNetworkdRefusesAFileThatNamesAVlanBridgeOrBond(t *testing.T) {
	for _, key := range []string{"VLAN=eth0.100", "Bridge=br0", "Bond=bond0"} {
		t.Run(key, func(t *testing.T) {
			n := newBK(t, "networkctl", "systemctl")
			n.put(t, "/etc/systemd/network/10-eth0.network", "[Match]\nName=eth0\n[Network]\nDHCP=yes\n"+key+"\n")
			n.canned["networkctl status --no-pager eth0"] = "Network File: /etc/systemd/network/10-eth0.network\n"
			assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "built on this interface or it belongs to one")
		})
	}
}
