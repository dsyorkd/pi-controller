package services

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func node(id uint, name string) *models.Node {
	n := &models.Node{Name: name, IPAddress: "192.168.4.1"}
	n.ID = id
	return n
}

func TestBuildNetworkMapJoinsNodesIntoSegmentsAndInfersRouter(t *testing.T) {
	lan := &pb.GetNetworkInfoResponse{
		DefaultGateway: "192.168.4.1", DefaultGatewayInterface: "eth0",
		Neighbors: []*pb.NetworkNeighbor{{Ip: "192.168.4.1", Mac: "aa:bb:cc:00:00:01", Interface: "eth0"}},
		Interfaces: []*pb.NetworkInterfaceInfo{
			{Name: "eth0", Up: true, Kind: "physical", Addresses: []string{"192.168.4.12/24", "fe80::1/64"}, SpeedMbps: 1000},
			{Name: "cni0", Up: true, Kind: "virtual", Addresses: []string{"10.42.0.1/24"}},
		},
	}
	vlan := &pb.GetNetworkInfoResponse{
		DefaultGateway: "192.168.4.1", DefaultGatewayInterface: "eth0",
		Interfaces: []*pb.NetworkInterfaceInfo{
			{Name: "eth0", Up: true, Kind: "physical", Addresses: []string{"192.168.4.15/24"}},
			{Name: "eth0.20", Up: true, Kind: "vlan", VlanId: 20, Parent: "eth0", Addresses: []string{"10.20.0.5/24"}},
			{Name: "wlan0", Up: false, Kind: "wifi", Addresses: []string{"192.168.9.5/24"}},
		},
	}
	m := BuildNetworkMap([]NodeNetwork{
		{Node: node(1, "pi-03"), Info: lan},
		{Node: node(2, "pi-05"), Info: vlan},
		{Node: node(3, "pi-06"), Info: nil},
	})

	require.Len(t, m.Nodes, 3)
	assert.False(t, m.Nodes[2].Reachable)

	// An interface with no address must serialise as [], not null: the UI loops over it.
	noAddr := BuildNetworkMap([]NodeNetwork{{Node: node(9, "n"), Info: &pb.GetNetworkInfoResponse{
		Interfaces: []*pb.NetworkInterfaceInfo{{Name: "veth1", Up: true, Kind: "virtual"}},
	}}})
	raw, err := json.Marshal(noAddr)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"addresses":[]`)
	assert.NotContains(t, string(raw), `"addresses":null`)

	// cni0 (virtual) and the down wifi interface do not make segments.
	require.Len(t, m.Segments, 2)
	assert.Equal(t, "10.20.0.0/24", m.Segments[0].ID)
	assert.Equal(t, "vlan", m.Segments[0].Kind)
	assert.EqualValues(t, 20, m.Segments[0].VLANID)
	assert.Equal(t, "192.168.4.0/24", m.Segments[1].ID)
	assert.Equal(t, "lan", m.Segments[1].Kind)
	assert.Equal(t, "192.168.4.1", m.Segments[1].Gateway)

	require.Len(t, m.Devices, 1)
	assert.Equal(t, "router", m.Devices[0].Kind)
	assert.Equal(t, "aa:bb:cc:00:00:01", m.Devices[0].MAC)

	var toLAN, tagged int
	for _, l := range m.Links {
		if l.To == "192.168.4.0/24" && l.From[:4] == "node" {
			toLAN++
		}
		if l.Tagged {
			tagged++
		}
	}
	assert.Equal(t, 2, toLAN)
	assert.Equal(t, 1, tagged)
}

func TestContainerBridgesAreNotSegmentsButALANBridgeIs(t *testing.T) {
	docker := &pb.GetNetworkInfoResponse{
		DefaultGateway: "192.168.4.1", DefaultGatewayInterface: "ens18",
		Interfaces: []*pb.NetworkInterfaceInfo{
			{Name: "ens18", Up: true, Kind: "physical", Addresses: []string{"192.168.4.208/24"}},
			{Name: "docker0", Up: true, Kind: "bridge", Addresses: []string{"172.17.0.1/16"}},
			{Name: "cni0", Up: true, Kind: "bridge", Addresses: []string{"10.42.3.1/24"}},
		},
	}
	// A node that uses a bridge as its main interface (br0 holds the address).
	bridged := &pb.GetNetworkInfoResponse{
		DefaultGateway: "192.168.4.1", DefaultGatewayInterface: "br0",
		Interfaces: []*pb.NetworkInterfaceInfo{
			{Name: "br0", Up: true, Kind: "bridge", Addresses: []string{"192.168.4.20/24"}},
			{Name: "docker0", Up: true, Kind: "bridge", Addresses: []string{"172.17.0.1/16"}},
		},
	}
	a := node(1, "k3s-01")
	a.IPAddress = "192.168.4.208"
	b := node(2, "pve")
	b.IPAddress = "192.168.4.20"
	m := BuildNetworkMap([]NodeNetwork{{Node: a, Info: docker}, {Node: b, Info: bridged}})

	require.Len(t, m.Segments, 1)
	assert.Equal(t, "192.168.4.0/24", m.Segments[0].ID)
	assert.Equal(t, "192.168.4.1", m.Segments[0].Gateway)
	var lanLinks int
	for _, l := range m.Links {
		if l.To == "192.168.4.0/24" && l.From[:4] == "node" {
			lanLinks++
		}
	}
	assert.Equal(t, 2, lanLinks)
	// The interfaces are still listed on the node for its details.
	assert.Len(t, m.Nodes[0].Interfaces, 3)
}
