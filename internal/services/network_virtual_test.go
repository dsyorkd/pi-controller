package services

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func TestBuildOverlays_GroupsTunnelsAndIgnoresIdleOnes(t *testing.T) {
	flannel := func(addr string) *pb.GetNetworkInfoResponse {
		return &pb.GetNetworkInfoResponse{Interfaces: []*pb.NetworkInterfaceInfo{
			{Name: "eth0", Up: true, Kind: "physical", Addresses: []string{"192.168.4.12/24"}},
			{Name: "flannel.1", Up: true, Kind: "virtual", Addresses: []string{addr}},
			{Name: "tunl0", Up: true, Kind: "tunnel"}, // idle IP-in-IP device with no address
		}}
	}
	ts := &pb.GetNetworkInfoResponse{Interfaces: []*pb.NetworkInterfaceInfo{
		{Name: "tailscale0", Up: true, Kind: "tunnel", Addresses: []string{"100.64.0.3/32"}},
		{Name: "wg0", Up: true, Kind: "tunnel", Addresses: []string{"10.9.0.2/24"}},
		{Name: "wg1", Up: false, Kind: "tunnel", Addresses: []string{"10.8.0.2/24"}},
	}}
	got := BuildOverlays([]NodeNetwork{
		{Node: node(1, "pi-03"), Info: flannel("10.42.0.0/32")},
		{Node: node(2, "pi-04"), Info: flannel("10.42.1.0/32")},
		{Node: node(3, "pi-05"), Info: ts},
		{Node: node(4, "pi-06"), Info: nil},
	})
	byLabel := map[string]NetworkOverlay{}
	for _, o := range got {
		byLabel[o.Label] = o
	}
	require.Contains(t, byLabel, "Flannel VXLAN")
	assert.Equal(t, "vxlan", byLabel["Flannel VXLAN"].Kind)
	assert.Len(t, byLabel["Flannel VXLAN"].Members, 2)
	assert.Equal(t, "vpn", byLabel["Tailscale"].Kind)
	assert.Contains(t, byLabel, "WireGuard wg0")
	assert.NotContains(t, byLabel, "WireGuard wg1", "a down tunnel is not an overlay")
	assert.NotContains(t, byLabel, "Calico IP-in-IP", "tunl0 without an address is idle")
}

func TestBuildClusterView_MatchesNodesAndListsOnlyWhatIsExposed(t *testing.T) {
	c := models.Cluster{Name: "lab", Status: models.ClusterStatusActive, Network: models.ClusterNetwork{PodCIDR: "10.42.0.0/16", ServiceCIDR: "10.43.0.0/16"}}
	c.ID = 7
	pi4 := models.Node{Name: "pi-04", IPAddress: "192.168.4.14", Role: models.NodeRoleMaster}
	pi4.ID = 4
	pi9 := models.Node{Name: "pi-09", IPAddress: "192.168.4.19", Role: models.NodeRoleWorker}
	pi9.ID = 9
	topo := &k8s.NetworkTopology{
		Nodes: []k8s.TopologyNode{{Name: "pi-04.lan", InternalIP: "192.168.4.14", PodCIDRs: []string{"10.42.0.0/24"}, Ready: true, Pods: 7}, {Name: "stranger", InternalIP: "10.1.1.1"}},
		Services: []k8s.ServiceInfo{
			{Name: "kubernetes", Namespace: "default", Type: "ClusterIP", ClusterIP: "10.43.0.1"},
			{Name: "web", Namespace: "shop", Type: "LoadBalancer", ExternalIPs: []string{"192.168.4.200"}, Ports: []string{"80/TCP"}},
		},
		PolicyCount: map[string]int{"shop": 2, "dev": 1},
		Policies: []k8s.TopologyPolicy{
			{Namespace: "dev", Name: "deny", AllPods: true, Ingress: true, DenyAll: true},
			{Namespace: "shop", Name: "web", Ingress: true},
			{Namespace: "shop", Name: "deny-egress", AllPods: true, Egress: true, DenyAll: true},
			{Namespace: "shop", Name: "deny-ingress", AllPods: true, Ingress: true, DenyAll: true},
		},
	}
	v := BuildClusterView(c, []models.Node{pi4, pi9}, topo, nil)
	assert.Equal(t, "flannel", v.CNI, "defaults to flannel")
	assert.True(t, v.Reachable)
	assert.Equal(t, 2, v.ServiceCount)
	require.Len(t, v.Exposed, 1)
	assert.Equal(t, "web", v.Exposed[0].Name)
	assert.Equal(t, 3, v.PolicyCount)
	assert.Equal(t, []string{"dev", "shop"}, v.DeniesByDefault, "each namespace once")
	assert.Len(t, v.Policies, 4)

	byName := map[string]NetworkClusterNode{}
	for _, n := range v.Nodes {
		byName[n.Name] = n
	}
	assert.Equal(t, uint(4), byName["pi-04"].NodeID, "matched by address, named after the fleet node")
	assert.Equal(t, "master", byName["pi-04"].Role)
	assert.Equal(t, 7, byName["pi-04"].Pods)
	assert.Equal(t, uint(0), byName["stranger"].NodeID, "kept even though the fleet doesn't know it")
	assert.Equal(t, uint(9), byName["pi-09"].NodeID, "fleet member Kubernetes has not reported")
}

func TestBuildClusterView_ErrorsAreFriendlyAndNeverNil(t *testing.T) {
	c := models.Cluster{Name: "lab", Status: models.ClusterStatusActive}
	v := BuildClusterView(c, nil, nil, ErrClusterUnreachable)
	assert.Equal(t, "The cluster's Kubernetes API is unreachable", v.Error)
	assert.False(t, v.Reachable)
	assert.NotNil(t, v.Nodes)
	assert.NotNil(t, v.Exposed)
	assert.NotNil(t, v.Ingresses)
	v = BuildClusterView(c, nil, nil, errors.New("tls: bad certificate for 10.0.0.1"))
	assert.NotContains(t, v.Error, "10.0.0.1", "raw errors stay in the log")
}

type fakeTopo struct {
	calls atomic.Int32
	err   error
}

func (f *fakeTopo) NetworkTopology(_ context.Context, _ uint) (*k8s.NetworkTopology, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return &k8s.NetworkTopology{Nodes: []k8s.TopologyNode{{Name: "pi-04", InternalIP: "192.168.4.14"}}, PolicyCount: map[string]int{}}, nil
}

func TestClusterViews_CachesAndSkipsClustersWithoutAPI(t *testing.T) {
	svc, db := newUnifiFixture(t) // any migrated database will do
	_ = svc
	up := models.Cluster{Name: "up", Status: models.ClusterStatusActive, KubeConfig: "x"}
	pending := models.Cluster{Name: "pending", Status: models.ClusterStatusPending}
	require.NoError(t, db.DB().Create(&up).Error)
	require.NoError(t, db.DB().Create(&pending).Error)

	ns := NewNetworkService(db, nil)
	ft := &fakeTopo{}
	ns.SetClusters(ft)
	views := ns.clusterViews(context.Background())
	require.Len(t, views, 2)
	assert.EqualValues(t, 1, ft.calls.Load(), "only the cluster with an API is asked")
	assert.True(t, views[1].Reachable) // name order: pending, up
	assert.False(t, views[0].Reachable)

	ns.clusterViews(context.Background())
	assert.EqualValues(t, 1, ft.calls.Load(), "second look is served from the cache")

	ft2 := &fakeTopo{err: ErrClusterUnreachable}
	ns2 := NewNetworkService(db, nil)
	ns2.SetClusters(ft2)
	v := ns2.clusterViews(context.Background())
	assert.NotEmpty(t, v[1].Error)
}

func TestNetworkMap_VirtualListsSerialiseAsEmptyArrays(t *testing.T) {
	raw, err := json.Marshal(BuildNetworkMap(nil))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"overlays":[]`)
	assert.Contains(t, string(raw), `"clusters":[]`)
}
