package services

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	virtualCallTimeout = 8 * time.Second
	virtualCacheTTL    = 20 * time.Second
)

// ClusterTopologyReader reads the virtual network of one cluster. The cluster
// explorer satisfies it.
type ClusterTopologyReader interface {
	NetworkTopology(ctx context.Context, clusterID uint) (*k8s.NetworkTopology, error)
}

// NetworkClusterNode is a node of a cluster with its pod range.
type NetworkClusterNode struct {
	NodeID   uint     `json:"node_id,omitempty"` // 0 when Kubernetes has a node the fleet doesn't know
	Name     string   `json:"name"`
	Role     string   `json:"role,omitempty"`
	PodCIDRs []string `json:"pod_cidrs"`
	Ready    bool     `json:"ready"`
	Pods     int      `json:"pods"`
}

// NetworkExposedService is a service reachable from outside its cluster.
type NetworkExposedService struct {
	Name        string   `json:"name"`
	Namespace   string   `json:"namespace"`
	Type        string   `json:"type"`
	ClusterIP   string   `json:"cluster_ip"`
	ExternalIPs []string `json:"external_ips"`
	Ports       []string `json:"ports"`
}

// NetworkCluster is a cluster's virtual network: the ranges it uses, the nodes
// that carry it, and what it exposes. Small on purpose: only what is reachable
// from outside is listed in full, the rest is counted.
type NetworkCluster struct {
	ID             uint                    `json:"id"`
	Name           string                  `json:"name"`
	Status         string                  `json:"status"`
	CNI            string                  `json:"cni"`
	FlannelBackend string                  `json:"flannel_backend,omitempty"`
	PodCIDR        string                  `json:"pod_cidr,omitempty"`
	ServiceCIDR    string                  `json:"service_cidr,omitempty"`
	Reachable      bool                    `json:"reachable"`
	Error          string                  `json:"error,omitempty"`
	Nodes          []NetworkClusterNode    `json:"nodes"`
	Exposed        []NetworkExposedService `json:"exposed"`
	ServiceCount   int                     `json:"service_count"`
	Ingresses      []k8s.TopologyIngress   `json:"ingresses"`
	PolicyCount    int                     `json:"policy_count"`
	// Policies lists up to maxMapPolicies network policies; PolicyCount is the true total.
	Policies []k8s.TopologyPolicy `json:"policies"`
	// DeniesByDefault names the namespaces that have a default-deny policy.
	DeniesByDefault []string `json:"denies_by_default"`
}

const maxMapPolicies = 50

// NetworkOverlay is a tunnel or VPN that spans nodes: a CNI's VXLAN, a
// WireGuard mesh, a Tailscale network.
type NetworkOverlay struct {
	ID      string                 `json:"id"`
	Kind    string                 `json:"kind"` // vxlan, ipip, wireguard, vpn
	Label   string                 `json:"label"`
	Members []NetworkOverlayMember `json:"members"`
}

// NetworkOverlayMember is one node's end of an overlay.
type NetworkOverlayMember struct {
	NodeID    uint   `json:"node_id"`
	Interface string `json:"interface"`
	Address   string `json:"address,omitempty"`
}

type overlayRule struct {
	match func(name string) bool
	kind  string
	label string // fixed label, or "" to use the interface name
}

var overlayRules = []overlayRule{
	{func(n string) bool { return strings.HasPrefix(n, "flannel-wg") }, "wireguard", "Flannel WireGuard"},
	{func(n string) bool { return strings.HasPrefix(n, "flannel.") || strings.HasPrefix(n, "flannel-v6.") }, "vxlan", "Flannel VXLAN"},
	{func(n string) bool { return n == "cilium_vxlan" }, "vxlan", "Cilium VXLAN"},
	{func(n string) bool { return n == "cilium_wg0" }, "wireguard", "Cilium WireGuard"},
	{func(n string) bool { return n == "vxlan.calico" }, "vxlan", "Calico VXLAN"},
	{func(n string) bool { return n == "tunl0" }, "ipip", "Calico IP-in-IP"},
	{func(n string) bool { return n == "wireguard.cali" }, "wireguard", "Calico WireGuard"},
	{func(n string) bool { return strings.HasPrefix(n, "tailscale") }, "vpn", "Tailscale"},
	{func(n string) bool { return n == "wt0" }, "vpn", "NetBird"},
	{func(n string) bool { return strings.HasPrefix(n, "nebula") }, "vpn", "Nebula"},
	{func(n string) bool { return strings.HasPrefix(n, "zt") }, "vpn", "ZeroTier"},
	{func(n string) bool { return strings.HasPrefix(n, "wg") }, "wireguard", ""},
}

// BuildOverlays groups the tunnel interfaces the nodes report into overlays.
// An interface counts only when it is up and has an address, so a Calico node
// with an idle tunl0 does not claim an IP-in-IP network. Pure.
func BuildOverlays(in []NodeNetwork) []NetworkOverlay {
	byID := map[string]*NetworkOverlay{}
	for _, nn := range in {
		if nn.Info == nil {
			continue
		}
		for _, ifc := range nn.Info.Interfaces {
			if !ifc.Up || len(ifc.Addresses) == 0 {
				continue
			}
			for _, r := range overlayRules {
				if !r.match(ifc.Name) {
					continue
				}
				label := r.label
				if label == "" {
					label = "WireGuard " + ifc.Name
				}
				id := "overlay:" + strings.ToLower(strings.ReplaceAll(label, " ", "-"))
				o := byID[id]
				if o == nil {
					o = &NetworkOverlay{ID: id, Kind: r.kind, Label: label, Members: []NetworkOverlayMember{}}
					byID[id] = o
				}
				o.Members = append(o.Members, NetworkOverlayMember{NodeID: nn.Node.ID, Interface: ifc.Name, Address: ifc.Addresses[0]})
				break
			}
		}
	}
	out := make([]NetworkOverlay, 0, len(byID))
	for _, o := range byID {
		sort.Slice(o.Members, func(i, j int) bool { return o.Members[i].NodeID < o.Members[j].NodeID })
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// BuildClusterView joins a cluster's settings, its fleet nodes and what
// Kubernetes reported. topo may be nil, with err saying why. Pure.
func BuildClusterView(c models.Cluster, members []models.Node, topo *k8s.NetworkTopology, err error) NetworkCluster {
	cni := c.Network.CNI
	if cni == "" {
		cni = "flannel"
	}
	v := NetworkCluster{
		ID: c.ID, Name: c.Name, Status: string(c.Status), CNI: cni, FlannelBackend: c.Network.FlannelBackend,
		PodCIDR: c.Network.PodCIDR, ServiceCIDR: c.Network.ServiceCIDR,
		Nodes: []NetworkClusterNode{}, Exposed: []NetworkExposedService{}, Ingresses: []k8s.TopologyIngress{},
		Policies: []k8s.TopologyPolicy{}, DeniesByDefault: []string{},
	}
	byIP := map[string]models.Node{}
	byName := map[string]models.Node{}
	for _, n := range members {
		byIP[n.IPAddress] = n
		byName[strings.ToLower(n.Name)] = n
	}
	seen := map[uint]bool{}
	if topo != nil {
		v.Reachable = true
		for _, kn := range topo.Nodes {
			cn := NetworkClusterNode{Name: kn.Name, PodCIDRs: kn.PodCIDRs, Ready: kn.Ready, Pods: kn.Pods}
			if cn.PodCIDRs == nil {
				cn.PodCIDRs = []string{}
			}
			fn, ok := byIP[kn.InternalIP]
			if !ok {
				fn, ok = byName[strings.ToLower(kn.Name)]
			}
			if ok {
				cn.NodeID, cn.Role, cn.Name = fn.ID, string(fn.Role), fn.Name
				seen[fn.ID] = true
			}
			v.Nodes = append(v.Nodes, cn)
		}
		v.ServiceCount = len(topo.Services)
		for _, s := range topo.Services {
			if s.Type == "LoadBalancer" || s.Type == "NodePort" || len(s.ExternalIPs) > 0 {
				v.Exposed = append(v.Exposed, NetworkExposedService{Name: s.Name, Namespace: s.Namespace, Type: s.Type, ClusterIP: s.ClusterIP, ExternalIPs: nonNil(s.ExternalIPs), Ports: nonNil(s.Ports)})
			}
		}
		if topo.Ingresses != nil {
			v.Ingresses = topo.Ingresses
		}
		for _, n := range topo.PolicyCount {
			v.PolicyCount += n
		}
		denied := map[string]bool{}
		for _, p := range topo.Policies {
			if p.DenyAll && !denied[p.Namespace] {
				denied[p.Namespace] = true
				v.DeniesByDefault = append(v.DeniesByDefault, p.Namespace)
			}
			if len(v.Policies) < maxMapPolicies {
				v.Policies = append(v.Policies, p)
			}
		}
	} else if err != nil {
		v.Error = virtualErrorText(err)
	}
	// Fleet nodes Kubernetes has not reported (cluster not up yet, or API down).
	for _, n := range members {
		if !seen[n.ID] {
			v.Nodes = append(v.Nodes, NetworkClusterNode{NodeID: n.ID, Name: n.Name, Role: string(n.Role), PodCIDRs: []string{}})
		}
	}
	sort.Slice(v.Nodes, func(i, j int) bool { return v.Nodes[i].Name < v.Nodes[j].Name })
	return v
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func virtualErrorText(err error) string {
	switch {
	case errors.Is(err, ErrClusterUnreachable):
		return "The cluster's Kubernetes API is unreachable"
	case errors.Is(err, ErrConflict):
		return "The cluster has no Kubernetes API yet"
	}
	return "Could not read the cluster's network"
}

type clusterCache struct {
	at   time.Time
	view NetworkCluster
}

// SetClusters lets the map include each cluster's virtual network.
func (s *NetworkService) SetClusters(r ClusterTopologyReader) { s.topo = r }

// clusterViews reads every cluster's virtual network, in parallel, with a short
// cache so several viewers and the live watcher don't multiply API calls.
func (s *NetworkService) clusterViews(ctx context.Context) []NetworkCluster {
	var clusters []models.Cluster
	if err := s.db.DB().Order("name").Find(&clusters).Error; err != nil {
		return []NetworkCluster{}
	}
	var nodes []models.Node
	_ = s.db.DB().Where("cluster_id IS NOT NULL").Find(&nodes).Error
	members := map[uint][]models.Node{}
	for _, n := range nodes {
		members[*n.ClusterID] = append(members[*n.ClusterID], n)
	}

	out := make([]NetworkCluster, len(clusters))
	var wg sync.WaitGroup
	for i, c := range clusters {
		s.cacheMu.Lock()
		hit, ok := s.clusterCache[c.ID]
		s.cacheMu.Unlock()
		live := s.topo != nil && c.KubeConfig != "" && (c.Status == models.ClusterStatusActive || c.Status == models.ClusterStatusDegraded || c.Status == models.ClusterStatusMaintenance)
		if ok && time.Since(hit.at) < virtualCacheTTL && hit.view.Status == string(c.Status) {
			out[i] = hit.view
			continue
		}
		if !live {
			out[i] = BuildClusterView(c, members[c.ID], nil, nil)
			continue
		}
		wg.Add(1)
		go func(i int, c models.Cluster) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, virtualCallTimeout)
			defer cancel()
			topo, err := s.topo.NetworkTopology(cctx, c.ID)
			out[i] = BuildClusterView(c, members[c.ID], topo, err)
			s.cacheMu.Lock()
			s.clusterCache[c.ID] = clusterCache{at: time.Now(), view: out[i]}
			s.cacheMu.Unlock()
		}(i, c)
	}
	wg.Wait()
	return out
}
