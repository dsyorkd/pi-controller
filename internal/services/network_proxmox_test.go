package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func proxmoxTestMap() *NetworkMap {
	return &NetworkMap{
		Nodes: []NetworkNodeView{
			{ID: 1, Name: "pi-03", IPAddress: "192.168.4.12", Interfaces: []NetworkInterfaceView{{Name: "eth0", MAC: "dc:a6:32:00:00:03", Addresses: []string{"192.168.4.12/24"}}}},
			// A node that is a virtual machine: its card has the MAC Proxmox gave the guest.
			{ID: 2, Name: "k3s-01", IPAddress: "192.168.4.208", Interfaces: []NetworkInterfaceView{{Name: "ens18", MAC: "BC:24:11:AA:00:01", Addresses: []string{"192.168.4.208/24"}}}},
			{ID: 3, Name: "mon-01", IPAddress: "192.168.4.30"},
			{ID: 4, Name: "pve-beast", IPAddress: "192.168.4.20"},
		},
		Segments: []NetworkSegment{
			{ID: "192.168.4.0/24", Kind: "lan", CIDR: "192.168.4.0/24"},
			{ID: "10.20.0.0/24", Kind: "vlan", CIDR: "10.20.0.0/24", VLANID: 20},
		},
	}
}

func proxmoxTestInventory() *ProxmoxInventory {
	return &ProxmoxInventory{
		Hosts: []ProxmoxHost{
			{Name: "pve-beast", Status: "online", IP: "192.168.4.20", NetworkKnown: true, Bridges: []ProxmoxBridge{
				{Name: "vmbr0", Type: "bridge", CIDR: "192.168.4.20/24", Gateway: "192.168.4.1", Ports: []string{"eno1"}, Active: true},
				{Name: "vmbr1", Type: "bridge", Ports: []string{}, Active: true},
			}},
		},
		Guests: []ProxmoxGuest{
			// Matched to a fleet node by its card's hardware address (case does not matter).
			{VMID: 100, Name: "kube", Kind: "vm", Node: "pve-beast", Status: "running", NICsKnown: true,
				NICs: []ProxmoxNIC{{Name: "net0", Model: "virtio", MAC: "bc:24:11:aa:00:01", Bridge: "vmbr0"}}},
			// Matched by name, tagged onto the VLAN segment.
			{VMID: 101, Name: "MON-01", Kind: "vm", Node: "pve-beast", Status: "running", NICsKnown: true,
				NICs: []ProxmoxNIC{{Name: "net0", Bridge: "vmbr0", VLAN: 20}}},
			// A container with a static address: on that segment, and the same address as a node.
			{VMID: 102, Name: "pihole", Kind: "ct", Node: "pve-beast", Status: "running", NICsKnown: true,
				NICs: []ProxmoxNIC{{Name: "net0", MAC: "bc:24:11:aa:00:09", Bridge: "vmbr0", IP: "192.168.4.30"}}},
			// Tagged for a VLAN the map has no segment for: not placed on the bridge's LAN by mistake.
			{VMID: 103, Name: "iot", Kind: "vm", Node: "pve-beast", Status: "stopped", NICsKnown: true,
				NICs: []ProxmoxNIC{{Name: "net0", Bridge: "vmbr0", VLAN: 99}}},
			// Untagged on a bridge with an address: on the bridge's segment. Nothing matches it.
			{VMID: 104, Name: "scratch", Kind: "vm", Node: "pve-beast", Status: "running", NICsKnown: true,
				NICs: []ProxmoxNIC{{Name: "net0", Bridge: "vmbr0"}}},
			// A template is listed but never tied to a node, even with a matching name.
			{VMID: 9000, Name: "pi-03", Kind: "vm", Node: "pve-beast", Status: "stopped", Template: true},
			// A guest whose cards could not be read yet.
			{VMID: 105, Name: "later", Kind: "vm", Node: "pve-beast", Status: "running"},
			// A guest on a host that is not in the inventory's hosts is not shown anywhere.
			{VMID: 200, Name: "orphan", Kind: "vm", Node: "pve-gone", Status: "running"},
		},
		Truncated: true,
	}
}

func TestApplyProxmox_TiesGuestsToNodesAndSegments(t *testing.T) {
	m := proxmoxTestMap()
	ApplyProxmox(m, proxmoxTestInventory())

	require.NotNil(t, m.Proxmox)
	assert.True(t, m.Proxmox.Connected)
	assert.True(t, m.Proxmox.Partial)
	require.Len(t, m.Hypervisors, 1)
	hv := m.Hypervisors[0]
	assert.Equal(t, "pve:pve-beast", hv.ID)
	assert.Equal(t, uint(4), hv.NodeID, "the host is a fleet node when its address matches")
	require.Len(t, hv.Bridges, 2)
	assert.Equal(t, "192.168.4.0/24", hv.Bridges[0].Segment)
	assert.Empty(t, hv.Bridges[1].Segment)

	g := map[int]NetworkGuest{}
	for _, x := range hv.Guests {
		g[x.VMID] = x
	}
	assert.NotContains(t, g, 200)
	assert.Equal(t, uint(2), g[100].NodeID)
	assert.Equal(t, "mac", g[100].Match)
	assert.Equal(t, "192.168.4.0/24", g[100].NICs[0].Segment, "through the node's own card address")
	assert.Equal(t, uint(3), g[101].NodeID)
	assert.Equal(t, "name", g[101].Match)
	assert.Equal(t, "10.20.0.0/24", g[101].NICs[0].Segment, "by its VLAN tag")
	assert.Equal(t, uint(3), g[102].NodeID)
	assert.Equal(t, "ip", g[102].Match)
	assert.Equal(t, "192.168.4.0/24", g[102].NICs[0].Segment)
	assert.Empty(t, g[103].NICs[0].Segment, "an unknown VLAN is left unplaced")
	assert.Zero(t, g[103].NodeID)
	assert.Equal(t, "192.168.4.0/24", g[104].NICs[0].Segment, "untagged, so on the bridge's own segment")
	assert.Zero(t, g[9000].NodeID, "a template is not a node")
	assert.True(t, g[9000].Template)
	assert.False(t, g[105].NICsKnown)
	assert.NotNil(t, g[105].NICs, "an empty list, never null")
}

func TestApplyProxmox_EncodesEmptyListsNotNull(t *testing.T) {
	m := proxmoxTestMap()
	ApplyProxmox(m, &ProxmoxInventory{Hosts: []ProxmoxHost{{Name: "pve1", Status: "offline"}}})
	hv := m.Hypervisors[0]
	assert.NotNil(t, hv.Bridges)
	assert.NotNil(t, hv.Guests)
	assert.Zero(t, hv.NodeID)
}
