package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func suggestFixture() SuggestInput {
	return SuggestInput{
		Map: &NetworkMap{
			Segments: []NetworkSegment{
				{ID: "192.168.4.0/24", Kind: "lan", CIDR: "192.168.4.0/24", Gateway: "192.168.4.1"},
				{ID: "10.20.0.0/24", Kind: "vlan", CIDR: "10.20.0.0/24", VLANID: 20},
			},
			Devices: []NetworkDevice{{ID: "gw", Kind: "router", IP: "192.168.4.1"}},
			Nodes: []NetworkNodeView{
				{ID: 1, Name: "pi-03", Reachable: true, Interfaces: []NetworkInterfaceView{{Name: "eth0", Addresses: []string{"192.168.4.12/24"}}}},
				{ID: 2, Name: "pi-05", Reachable: true, Interfaces: []NetworkInterfaceView{{Name: "eth0", Addresses: []string{"192.168.4.15/24"}}, {Name: "eth0.20", Addresses: []string{"10.20.0.5/24"}}}},
				{ID: 3, Name: "zero", Reachable: true, Interfaces: []NetworkInterfaceView{{Name: "wlan0", Addresses: []string{"10.20.0.9/24"}}}},
			},
		},
		Nodes: []models.Node{
			{ID: 1, Name: "pi-03", Architecture: "aarch64", Memory: 8 << 30, Status: models.NodeStatusReady},
			{ID: 2, Name: "pi-05", Architecture: "aarch64", Memory: 4 << 30, Status: models.NodeStatusReady},
			{ID: 3, Name: "zero", Architecture: "armv7l", Memory: 400 << 20, Status: models.NodeStatusReady},
			{ID: 4, Name: "down", Architecture: "aarch64", Memory: 4 << 30, Status: models.NodeStatusFailed},
		},
	}
}

func TestSuggestVLANPicksFreeIDAndRange(t *testing.T) {
	in := suggestFixture()
	in.Objects = []models.NetworkObject{{Kind: "vlan", Config: models.JSONMap{"vlan_id": float64(10), "cidr": "10.10.0.0/24"}}}
	s, err := Suggest(in, SuggestRequest{Kind: "vlan"})
	require.NoError(t, err)
	assert.EqualValues(t, 30, s.Config["vlan_id"], "10 is drawn and 20 is discovered")
	assert.Equal(t, "vlan-30", s.Name)
	assert.Equal(t, "10.11.0.0/24", s.Config["cidr"], "skips 10.10 (drawn); 10.20 is the discovered VLAN but the free range starts at the first unused 10.x")
	assert.Equal(t, "10.11.0.1", s.Config["gateway"])
}

func TestSuggestMetalLBUsesGatewaySubnetAndWarnsAboutOtherNodes(t *testing.T) {
	s, err := Suggest(suggestFixture(), SuggestRequest{Kind: "lb"})
	require.NoError(t, err)
	assert.Equal(t, "metallb-l2", s.Config["type"])
	assert.Equal(t, "192.168.4.200", s.Config["pool_start"])
	assert.Equal(t, []string{"pi-03", "pi-05"}, s.Config["announce_from"])
	var warned bool
	for _, c := range s.Checks {
		if !c.OK {
			warned = true
			assert.Contains(t, c.Text, "zero")
		}
	}
	assert.True(t, warned, "zero is on another network and won't announce")
}

func TestSuggestMetalLBDetectsAddressClash(t *testing.T) {
	in := suggestFixture()
	in.Map.Nodes[0].Interfaces[0].Addresses = []string{"192.168.4.205/24"}
	s, _ := Suggest(in, SuggestRequest{Kind: "lb"})
	require.NotEmpty(t, s.Checks)
	assert.False(t, s.Checks[0].OK)
	assert.Contains(t, s.Checks[0].Text, "pi-03")
}

func TestSuggestSDNRecommendsFlannelAndExplainsCilium(t *testing.T) {
	s, _ := Suggest(suggestFixture(), SuggestRequest{Kind: "sdn"})
	var rec, cilium SuggestOption
	for _, o := range s.Options {
		if o.Recommended {
			rec = o
		}
		if o.Value == "cilium" {
			cilium = o
		}
	}
	assert.Equal(t, "flannel-vxlan", rec.Value)
	assert.Contains(t, cilium.Reason, "zero is 32-bit")
	assert.Equal(t, "10.42.0.0/16", s.Config["pod_cidr"])
	assert.True(t, s.Checks[0].OK)
}

func TestSuggestSDNFlagsOverlappingPodRange(t *testing.T) {
	in := suggestFixture()
	in.Map.Segments = append(in.Map.Segments, NetworkSegment{ID: "10.42.0.0/24", CIDR: "10.42.0.0/24"})
	s, _ := Suggest(in, SuggestRequest{Kind: "sdn"})
	assert.False(t, s.Checks[0].OK)
	assert.Contains(t, s.Checks[0].Text, "10.42.0.0/16")
}

func TestSuggestServiceFitExplainsWhyNot(t *testing.T) {
	s, _ := Suggest(suggestFixture(), SuggestRequest{Kind: "service", Type: "mariadb"})
	fits := map[string]NodeFit{}
	for _, f := range s.Fits {
		fits[f.Name] = f
	}
	assert.True(t, fits["pi-03"].Fits)
	assert.False(t, fits["zero"].Fits)
	assert.Contains(t, fits["zero"].Reason, "512 MiB")
	assert.False(t, fits["down"].Fits)
	assert.Contains(t, fits["down"].Reason, "not ready")
	assert.True(t, s.Fits[0].Fits, "fitting nodes are listed first")
}

func TestSuggestRouterFillsDiscoveredGateway(t *testing.T) {
	s, _ := Suggest(suggestFixture(), SuggestRequest{Kind: "router"})
	assert.Equal(t, "192.168.4.1", s.Config["ip"])
}

func TestSuggestRejectsUnknownKind(t *testing.T) {
	_, err := Suggest(SuggestInput{}, SuggestRequest{Kind: "toaster"})
	assert.ErrorIs(t, err, ErrInvalidInput)
}
