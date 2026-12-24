package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bkEnv is a node with the given tools whose commands are recorded. ipOut is what `ip addr show` says now.
type bkNode struct {
	sysEnv
	mu     sync.Mutex
	cmds   []string
	ipOut  string
	canned map[string]string
	// scratch replaces what `netplan generate --root-dir` writes for a path under /run (empty text: not written).
	scratch map[string]string
	genErr  error
}

func newBK(t *testing.T, bins ...string) *bkNode {
	t.Helper()
	n := &bkNode{sysEnv: fakeEnv(t, append(bins, "ip"), nil), ipOut: "2: eth0    inet 10.1.0.50/24 brd 10.1.0.255 scope global eth0\n", canned: map[string]string{}}
	n.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		n.cmds = append(n.cmds, key)
		if out, ok := n.canned[key]; ok {
			return []byte(out), nil
		}
		switch {
		case name == "netplan" && len(args) == 3 && args[0] == "generate" && args[1] == "--root-dir":
			if n.genErr != nil {
				return []byte("boom"), n.genErr
			}
			// What the files on disk would generate: what is running now, unless a test says it differs.
			for _, dir := range []string{"/run/systemd/network"} {
				ents, _ := os.ReadDir(n.fs.path(dir))
				for _, en := range ents {
					if b, err := os.ReadFile(n.fs.path(dir + "/" + en.Name())); err == nil {
						n.scratch2(args[2], dir+"/"+en.Name(), string(b))
					}
				}
			}
			for rel, text := range n.scratch {
				n.scratch2(args[2], rel, text)
			}
			return nil, nil
		case name == "ip" && strings.Contains(key, "addr show dev"):
			return []byte(n.ipOut), nil
		case key == "ifup --version":
			return []byte("ifup version 0.8.41\n"), nil
		case key == "systemctl is-active systemd-networkd":
			return []byte("active\n"), nil
		case name == "netplan" || name == "ifup" || name == "ifdown" || name == "dhcpcd" || name == "networkctl" && args[0] != "status":
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	return n
}

func (n *bkNode) scratch2(root, rel, text string) {
	full := filepath.Join(root, rel)
	if text == "" {
		_ = os.Remove(full)
		return
	}
	_ = os.MkdirAll(filepath.Dir(full), 0o755)
	_ = os.WriteFile(full, []byte(text), 0o644)
}

func (n *bkNode) ran() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.cmds, "\n")
}

func (n *bkNode) put(t *testing.T, p, body string) {
	t.Helper()
	writeFile(t, n.fs.root, strings.TrimPrefix(p, "/"), body)
}

func (n *bkNode) read(p string) string {
	b, _ := os.ReadFile(filepath.Join(n.fs.root, strings.TrimPrefix(p, "/")))
	return string(b)
}

func (n *bkNode) planNet(t *testing.T, r ...string) string {
	t.Helper()
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq(r[0], r[1], r[2], r[3]))
	require.NoError(t, err)
	return p.Refused
}

const cloudInit = "network:\n  version: 2\n  ethernets:\n    eth0:\n      dhcp4: true\n"

func TestNetplanChangesOneFileOfItsOwnAndPutsItBack(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50-cloud-init.yaml", cloudInit)
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "DHCP", p.Before)
	assert.Contains(t, strings.Join(p.Steps, "|"), "99-pi-controller-eth0.yaml")

	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 1)
	require.NoError(t, err)
	body := n.read("/etc/netplan/99-pi-controller-eth0.yaml")
	assert.Contains(t, body, "dhcp4: false")
	assert.Contains(t, body, "addresses: [10.1.0.50/24]")
	assert.Contains(t, body, "via: 10.1.0.1")
	fi, _ := os.Stat(filepath.Join(n.fs.root, "etc/netplan/99-pi-controller-eth0.yaml"))
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	assert.Equal(t, cloudInit, n.read("/etc/netplan/50-cloud-init.yaml"), "the node's own file is never edited")
	assert.Less(t, strings.Index(n.ran(), "netplan generate"), strings.Index(n.ran(), "netplan apply"), "it is checked before it is applied")

	// Nobody confirms: the file goes and netplan is told again.
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Empty(t, n.read("/etc/netplan/99-pi-controller-eth0.yaml"))
	assert.Equal(t, 2, strings.Count(n.ran(), "netplan apply"), "applied once for the change and once to put it back")
}

func TestNetplanReadsItsOwnFileBackAndCanReturnToDHCP(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50-cloud-init.yaml", cloudInit)
	n.put(t, "/etc/netplan/99-pi-controller-eth0.yaml", netplanMarker+" x\nnetwork:\n  version: 2\n  ethernets:\n    eth0:\n      dhcp4: false\n      addresses: [10.1.0.50/24]\n      routes:\n        - to: 0.0.0.0/0\n          via: 10.1.0.1\n")
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "dhcp", "", ""))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "static 10.1.0.50/24 via 10.1.0.1", p.Before)
	n.ipOut = "2: eth0    inet 192.168.4.9/24 scope global eth0\n"
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "dhcp", "", ""), 60)
	require.NoError(t, err)
	assert.Contains(t, n.read("/etc/netplan/99-pi-controller-eth0.yaml"), "dhcp4: true")
}

func TestNetplanRefusesWhatAnotherFileWouldOverrideOrKeep(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"fixed address elsewhere": {map[string]string{"/etc/netplan/01.yaml": "network:\n  ethernets:\n    eth0:\n      addresses: [192.168.4.2/24]\n"}, "01.yaml sets a fixed IPv4 address"},
		"default route elsewhere": {map[string]string{"/etc/netplan/01.yaml": "network:\n  ethernets:\n    eth0:\n      dhcp4: false\n      routes:\n        - to: default\n          via: 192.168.4.1\n"}, "sets a default route"},
		"gateway4 elsewhere":      {map[string]string{"/etc/netplan/01.yaml": "network:\n  ethernets:\n    eth0:\n      gateway4: 192.168.4.1\n"}, "sets gateway4"},
		"later file":              {map[string]string{"/etc/netplan/01.yaml": cloudInit, "/etc/netplan/99-zz.yaml": "network:\n  ethernets:\n    eth0:\n      dhcp4: false\n"}, "read after the file this page writes"},
		"hands to NM":             {map[string]string{"/etc/netplan/01.yaml": "network:\n  renderer: NetworkManager\n  ethernets:\n    eth0:\n      dhcp4: true\n"}, "NetworkManager, which is not running"},
		"not in netplan":          {map[string]string{"/etc/netplan/01.yaml": "network:\n  ethernets:\n    eth9:\n      dhcp4: true\n"}, "is not set up in netplan"},
		"bond member":             {map[string]string{"/etc/netplan/01.yaml": cloudInit + "  bonds:\n    bond0:\n      interfaces: [eth0]\n"}, "part of bond0"},
		"unreadable yaml":         {map[string]string{"/etc/netplan/01.yaml": "network: [\n"}, "could not be parsed"},
		"the person's own file":   {map[string]string{"/etc/netplan/01.yaml": cloudInit, "/etc/netplan/99-pi-controller-eth0.yaml": "network:\n  ethernets:\n    eth0:\n      dhcp4: false\n"}, "was not written by Pi Controller"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			n := newBK(t, "netplan")
			for p, b := range tc.files {
				n.put(t, p, b)
			}
			assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), tc.want)
			_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
			if name != "unreadable yaml" {
				assert.Error(t, err)
			}
			assert.NotContains(t, n.ran(), "netplan apply", "a refused change is never applied")
		})
	}
}

func TestNetplanThatFailsItsCheckIsPutBackAndNeverApplied(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50-cloud-init.yaml", cloudInit)
	base := n.run
	n.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "netplan" && args[0] == "generate" {
			return []byte("Error in network definition"), os.ErrInvalid
		}
		return base(ctx, name, args...)
	}
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
	require.Error(t, err)
	assert.Empty(t, n.read("/etc/netplan/99-pi-controller-eth0.yaml"))
}

const ndStatus = "● 2: eth0\n             Link File: /usr/lib/systemd/network/99-default.link\n          Network File: /etc/systemd/network/10-eth0.network\n"

func ndNode(t *testing.T, network string) *bkNode {
	n := newBK(t, "networkctl", "systemctl")
	n.canned["networkctl status --no-pager eth0"] = ndStatus
	n.put(t, "/etc/systemd/network/10-eth0.network", network)
	return n
}

func TestNetworkdChangesADropInAndNeverTheFile(t *testing.T) {
	orig := "[Match]\nName=eth0\n\n[Network]\nDHCP=yes\n"
	n := ndNode(t, orig)
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "DHCP", p.Before)
	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 1)
	require.NoError(t, err)
	d := n.read("/etc/systemd/network/10-eth0.network.d/90-pi-controller.conf")
	assert.Contains(t, d, "DHCP=ipv6", "DHCP for IPv6 is kept")
	assert.Contains(t, d, "Address=10.1.0.50/24\n")
	assert.Contains(t, d, "Gateway=10.1.0.1\n")
	assert.Equal(t, orig, n.read("/etc/systemd/network/10-eth0.network"))
	assert.Less(t, strings.Index(n.ran(), "networkctl reload"), strings.Index(n.ran(), "networkctl reconfigure eth0"))
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Empty(t, n.read("/etc/systemd/network/10-eth0.network.d/90-pi-controller.conf"))
	assert.Equal(t, 2, strings.Count(n.ran(), "networkctl reconfigure eth0"), "configured again after the drop-in went")
}

func TestNetworkdRefusesWhatADropInCannotChange(t *testing.T) {
	cases := map[string]struct{ file, status, extra, want string }{
		"address section":    {"[Match]\nName=eth0\n[Network]\nDHCP=no\n[Address]\nAddress=192.168.4.9/24\n", ndStatus, "", "[Address] section"},
		"route section":      {"[Network]\nDHCP=no\n[Route]\nGateway=192.168.4.1\n", ndStatus, "", "[Route] section"},
		"fixed address":      {"[Network]\nDHCP=no\nAddress=192.168.4.9/24\nGateway=192.168.4.1\n", ndStatus, "", "a drop-in cannot take away"},
		"fixed in a drop-in": {"[Network]\nDHCP=no\n", ndStatus, "50-x.conf", "a drop-in cannot take away"},
		"generated file":     {"[Network]\nDHCP=yes\n", "Network File: /run/systemd/network/10-netplan-eth0.network\n", "", "generated file"},
		"no network file":    {"[Network]\nDHCP=yes\n", "Network File: n/a\n", "", "not set up by networkd"},
		"later drop-in":      {"[Network]\nDHCP=yes\n", ndStatus, "99-zz.conf", "read after the file this page writes"},
		"the person's own":   {"[Network]\nDHCP=yes\n", ndStatus, "90-pi-controller.conf", "was not written by Pi Controller"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			n := ndNode(t, tc.file)
			n.canned["networkctl status --no-pager eth0"] = tc.status
			if tc.extra != "" {
				body := "[Network]\nDHCP=no\n"
				if tc.extra == "50-x.conf" {
					body = "[Network]\nAddress=192.168.4.9/24\n"
				}
				n.put(t, "/etc/systemd/network/10-eth0.network.d/"+tc.extra, body)
			}
			assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), tc.want)
			_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
			assert.Error(t, err)
			assert.NotContains(t, n.ran(), "networkctl reload")
		})
	}
}

func TestTheToolThatManagesTheNetworkIsPickedInOrder(t *testing.T) {
	ctx := context.Background()
	n := newBK(t, "netplan", "networkctl", "systemctl", "nmcli")
	n.put(t, "/etc/netplan/50.yaml", cloudInit)
	assert.Equal(t, "netplan", netBackendFor(ctx, n.sysEnv).name(), "netplan sits above networkd")
	n.canned["nmcli -t -f RUNNING general"] = "running\n"
	assert.Equal(t, "NetworkManager", netBackendFor(ctx, n.sysEnv).name())
	m := newBK(t, "networkctl", "systemctl")
	assert.Equal(t, "systemd-networkd", netBackendFor(ctx, m.sysEnv).name())
	assert.Nil(t, netBackendFor(ctx, newBK(t).sysEnv))
}

func TestNetworkdTakesItsOwnStaticSettingsBackToDHCP(t *testing.T) {
	n := ndNode(t, "[Match]\nName=eth0\n[Network]\nDHCP=yes\n")
	n.put(t, "/etc/systemd/network/10-eth0.network.d/90-pi-controller.conf", netplanMarker+" x\n[Network]\nDHCP=ipv6\nAddress=10.1.0.50/24\nGateway=10.1.0.1\n")
	p, err := networkChange{}.plan(context.Background(), n.sysEnv, netReq("eth0", "dhcp", "", ""))
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	assert.Equal(t, "static 10.1.0.50/24 via 10.1.0.1", p.Before)
	n.ipOut = "2: eth0    inet 192.168.4.9/24 scope global eth0\n"
	_, err = newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "dhcp", "", ""), 60)
	require.NoError(t, err)
	d := n.read("/etc/systemd/network/10-eth0.network.d/90-pi-controller.conf")
	assert.Contains(t, d, "DHCP=yes")
	assert.NotContains(t, d, "Address=")
}

const gen = "/run/systemd/network/10-netplan-eth0.network"

func TestNetplanRefusesWhenTheFilesOnDiskDifferFromWhatIsRunning(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50-cloud-init.yaml", cloudInit)
	n.put(t, "/etc/netplan/60-other.yaml", "network:\n  ethernets:\n    eth5:\n      dhcp4: true\n")
	n.put(t, gen, "[Match]\nName=eth0\n[Network]\nDHCP=ipv4\n")
	// Everything on disk was applied: nothing differs, so the change is allowed.
	assert.Empty(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"))

	// Someone edited another file and has not applied it: what the files generate is not what runs.
	n.scratch = map[string]string{"/run/systemd/network/10-netplan-eth5.network": "[Match]\nName=eth5\n[Network]\nAddress=10.9.9.9/24\n"}
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(n.fs.root, "etc/netplan/60-other.yaml"), future, future))
	why := n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1")
	assert.Contains(t, why, "differ from what is running")
	assert.Contains(t, why, "10-netplan-eth5.network", "it names what differs")
	assert.Contains(t, why, "60-other.yaml", "and the file that was changed since")
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 60)
	require.Error(t, err)
	assert.NotContains(t, n.ran(), "netplan apply", "nothing is applied while another file waits")
	assert.Empty(t, n.read("/etc/netplan/99-pi-controller-eth0.yaml"))

	// A check that cannot be made is a refusal too, never a guess.
	n.scratch = nil
	n.genErr = os.ErrInvalid
	assert.Contains(t, n.planNet(t, "eth0", "static", "10.1.0.50/24", "10.1.0.1"), "could not check its files")
}

func TestAnUndoOfANetplanChangeIsNeverRefusedBecauseOfAnotherFilesEdit(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50-cloud-init.yaml", cloudInit)
	n.put(t, gen, "[Match]\nName=eth0\n[Network]\nDHCP=ipv4\n")
	c := newChanges(t)
	st, err := c.apply(context.Background(), n.sysEnv, netReq("eth0", "static", "10.1.0.50/24", "10.1.0.1"), 1)
	require.NoError(t, err)
	// While the change waits for its confirmation someone edits another file. The undo still has to run, because
	// the node could stay cut off otherwise; it applies everything on disk, which the PR says.
	n.scratch = map[string]string{"/run/systemd/network/10-netplan-eth5.network": "[Network]\nAddress=10.9.9.9/24\n"}
	n.genErr = os.ErrInvalid
	require.Eventually(t, func() bool { g, _ := c.get(n.sysEnv, st.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Empty(t, n.read("/etc/netplan/99-pi-controller-eth0.yaml"))
	assert.Equal(t, 2, strings.Count(n.ran(), "netplan apply"))
}

func TestNetplanMakesNoChangeOnANodeThatBootsFromTheNetworkEvenToAnotherInterface(t *testing.T) {
	n := newBK(t, "netplan")
	n.put(t, "/etc/netplan/50.yaml", cloudInit+"    eth1:\n      dhcp4: true\n")
	n.put(t, "/proc/self/mounts", "10.0.0.1:/srv/root / nfs rw 0 0\n")
	for _, dev := range []string{"eth0", "eth1"} {
		why := n.planNet(t, dev, "static", "10.1.0.50/24", "10.1.0.1")
		assert.Contains(t, why, "boots from the network", dev)
		assert.Contains(t, why, "netplan apply", dev)
	}
	_, err := newChanges(t).apply(context.Background(), n.sysEnv, netReq("eth1", "static", "10.1.0.50/24", "10.1.0.1"), 60)
	require.Error(t, err)
	assert.NotContains(t, n.ran(), "netplan generate")
	assert.Empty(t, n.read("/etc/netplan/99-pi-controller-eth1.yaml"))
}
