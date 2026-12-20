package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
}

func TestParseDefaultRoute(t *testing.T) {
	root := t.TempDir()
	// 0104A8C0 is 192.168.4.1 in little-endian hex.
	writeFile(t, root, "proc/net/route", "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n"+
		"eth0\t00000000\t0104A8C0\t0003\t0\t0\t100\t00000000\n"+
		"eth0\t0004A8C0\t00000000\t0001\t0\t0\t100\t00FFFFFF\n")
	gw, iface := parseDefaultRoute(netFS{root})
	assert.Equal(t, "192.168.4.1", gw)
	assert.Equal(t, "eth0", iface)
}

func TestParseDefaultRouteNone(t *testing.T) {
	gw, iface := parseDefaultRoute(netFS{t.TempDir()})
	assert.Empty(t, gw)
	assert.Empty(t, iface)
}

func TestParseVLANAndKind(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "proc/net/vlan/eth0.20", "eth0.20  VID: 20\t REORDER_HDR: 1  dev->priv_flags: 1021\nDevice: eth0\n")
	kind, id, parent := classifyInterface(netFS{root}, "eth0.20")
	assert.Equal(t, "vlan", kind)
	assert.EqualValues(t, 20, id)
	assert.Equal(t, "eth0", parent)

	writeFile(t, root, "sys/class/net/br0/bridge/stp_state", "0")
	writeFile(t, root, "sys/class/net/eth0/device/vendor", "x")
	writeFile(t, root, "sys/class/net/wlan0/wireless/status", "x")
	for name, want := range map[string]string{"br0": "bridge", "eth0": "physical", "wlan0": "wifi", "wg0": "tunnel", "cni0": "virtual"} {
		k, _, _ := classifyInterface(netFS{root}, name)
		assert.Equal(t, want, k, name)
	}
}

func TestParseARPAndDNSAndSpeed(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "proc/net/arp", "IP address       HW type     Flags       HW address            Mask     Device\n"+
		"192.168.4.15     0x1         0x2         dc:a6:32:00:00:05     *        eth0\n"+
		"192.168.4.99     0x1         0x0         00:00:00:00:00:00     *        eth0\n")
	n := parseARP(netFS{root})
	require.Len(t, n, 1)
	assert.Equal(t, "192.168.4.15", n[0].Ip)
	assert.Equal(t, "eth0", n[0].Interface)

	writeFile(t, root, "etc/resolv.conf", "# comment\nnameserver 192.168.4.12\nnameserver 1.1.1.1\nsearch lan\n")
	assert.Equal(t, []string{"192.168.4.12", "1.1.1.1"}, parseResolvConf(netFS{root}))

	writeFile(t, root, "sys/class/net/eth0/speed", "1000\n")
	writeFile(t, root, "sys/class/net/eth1/speed", "-1\n")
	assert.EqualValues(t, 1000, readSpeed(netFS{root}, "eth0"))
	assert.EqualValues(t, 0, readSpeed(netFS{root}, "eth1"))
}
