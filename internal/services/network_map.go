package services

import (
	"context"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// NetworkAgent is what NetworkService needs from a node's agent.
type NetworkAgent interface {
	NetworkInfo(ctx context.Context, node *models.Node) (*pb.GetNetworkInfoResponse, error)
}

// NetworkInterfaceView is one interface on a node.
type NetworkInterfaceView struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac"`
	MTU       int32    `json:"mtu"`
	Up        bool     `json:"up"`
	Addresses []string `json:"addresses"`
	Kind      string   `json:"kind"`
	VLANID    int32    `json:"vlan_id,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	SpeedMbps int64    `json:"speed_mbps,omitempty"`
}

// NetworkNodeView is a node on the map.
type NetworkNodeView struct {
	ID         uint                   `json:"id"`
	Name       string                 `json:"name"`
	IPAddress  string                 `json:"ip_address"`
	Status     string                 `json:"status"`
	Reachable  bool                   `json:"reachable"`
	Gateway    string                 `json:"gateway,omitempty"`
	DNSServers []string               `json:"dns_servers,omitempty"`
	Interfaces []NetworkInterfaceView `json:"interfaces"`
}

// NetworkSegment is a subnet or VLAN that at least one node is attached to.
type NetworkSegment struct {
	ID      string `json:"id"`   // the CIDR, for example 192.168.4.0/24
	Kind    string `json:"kind"` // lan or vlan
	CIDR    string `json:"cidr"`
	VLANID  int32  `json:"vlan_id,omitempty"`
	Gateway string `json:"gateway,omitempty"`
	Name    string `json:"name,omitempty"` // from the router integration, for example UniFi's network name
}

// NetworkDevice is something on the network that is not a node. Slice 1 only
// infers routers from the default gateway the nodes report.
type NetworkDevice struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // router, switch or ap
	Name   string `json:"name"`
	IP     string `json:"ip"`
	MAC    string `json:"mac,omitempty"`
	Model  string `json:"model,omitempty"`
	State  string `json:"state,omitempty"`
	Source string `json:"source,omitempty"` // empty when inferred, otherwise the integration, for example unifi
}

// NetworkLink joins a node or device to a segment.
type NetworkLink struct {
	From      string `json:"from"` // node:<id> or device:<id>
	To        string `json:"to"`   // segment id
	Interface string `json:"interface,omitempty"`
	Address   string `json:"address,omitempty"`
	SpeedMbps int64  `json:"speed_mbps,omitempty"`
	Tagged    bool   `json:"tagged,omitempty"`
}

// NetworkMap is the discovered physical and logical network.
type NetworkMap struct {
	Nodes    []NetworkNodeView `json:"nodes"`
	Segments []NetworkSegment  `json:"segments"`
	Devices  []NetworkDevice   `json:"devices"`
	Links    []NetworkLink     `json:"links"`
	Unifi    *UnifiMapInfo     `json:"unifi,omitempty"`
	// Overlays and Clusters are the virtual layer: tunnels and VPNs across
	// nodes, and each cluster's pod and service network.
	Overlays []NetworkOverlay `json:"overlays"`
	Clusters []NetworkCluster `json:"clusters"`
	// Hypervisors are machines that run virtual machines and containers, from
	// the Proxmox integration, with Proxmox saying whether it contributed.
	Hypervisors []NetworkHypervisor `json:"hypervisors"`
	Proxmox     *ProxmoxMapInfo     `json:"proxmox,omitempty"`
}

// UnifiMapInfo says whether the UniFi integration contributed to the map.
type UnifiMapInfo struct {
	Connected bool   `json:"connected"`
	Site      string `json:"site,omitempty"`
	Error     string `json:"error,omitempty"`
}

// NodeNetwork is one node with what its agent reported (nil when unreachable).
type NodeNetwork struct {
	Node *models.Node
	Info *pb.GetNetworkInfoResponse
}

// NetworkService builds the network map from what the nodes' agents report.
type NetworkService struct {
	db    *storage.Database
	agent NetworkAgent
	unifi *UnifiService
	pve   *ProxmoxService
	topo  ClusterTopologyReader

	cacheMu      sync.Mutex
	clusterCache map[uint]clusterCache
	mapMu        sync.Mutex
	mapAt        time.Time
	mapCached    *NetworkMap
}

// SetUnifi lets the map include devices and VLAN names from UniFi.
func (s *NetworkService) SetUnifi(u *UnifiService) { s.unifi = u }

// NewNetworkService creates a network service.
func NewNetworkService(db *storage.Database, agent NetworkAgent) *NetworkService {
	return &NetworkService{db: db, agent: agent, clusterCache: map[uint]clusterCache{}}
}

// Map asks every node's agent for its network layout, in parallel, and joins
// the answers into one map. A node that does not answer still appears,
// marked unreachable.
func (s *NetworkService) Map(ctx context.Context) (*NetworkMap, error) {
	// One build at a time, and a build under mapTTL old is reused, so several
	// viewers and the live watcher cost the nodes one round of calls, not many.
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	if s.mapCached != nil && time.Since(s.mapAt) < mapTTL {
		return s.mapCached, nil
	}
	m, err := s.build(ctx)
	if err != nil {
		return nil, err
	}
	s.mapCached, s.mapAt = m, time.Now()
	return m, nil
}

// mapTTL is how long a built map is reused.
const mapTTL = 4 * time.Second

func (s *NetworkService) build(ctx context.Context) (*NetworkMap, error) {
	var nodes []models.Node
	if err := s.db.DB().Order("name").Find(&nodes).Error; err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	results := make([]NodeNetwork, len(nodes))
	var wg sync.WaitGroup
	for i := range nodes {
		results[i].Node = &nodes[i]
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if info, err := s.agent.NetworkInfo(cctx, &nodes[i]); err == nil {
				results[i].Info = info
			}
		}(i)
	}
	wg.Wait()
	m := BuildNetworkMap(results)
	m.Overlays = BuildOverlays(results)
	m.Clusters = s.clusterViews(ctx)
	s.addUnifi(ctx, m)
	s.addProxmox(ctx, m)
	return m, nil
}

// layer2Kinds are the interface kinds that sit on a real network segment.
// Tunnels and virtual interfaces (CNI bridges, veth) belong to the overlay
// layer, which a later slice draws.
func onSegment(kind string) bool {
	switch kind {
	case "physical", "wifi", "vlan", "bridge", "bond":
		return true
	}
	return false
}

// BuildNetworkMap joins per-node reports into segments, inferred routers and
// links. It is pure so it can be tested without agents.
func BuildNetworkMap(in []NodeNetwork) *NetworkMap {
	m := &NetworkMap{Nodes: []NetworkNodeView{}, Segments: []NetworkSegment{}, Devices: []NetworkDevice{}, Links: []NetworkLink{}, Overlays: []NetworkOverlay{}, Clusters: []NetworkCluster{}, Hypervisors: []NetworkHypervisor{}}
	segs := map[string]*NetworkSegment{}
	devs := map[string]*NetworkDevice{}

	for _, nn := range in {
		view := NetworkNodeView{ID: nn.Node.ID, Name: nn.Node.Name, IPAddress: nn.Node.IPAddress, Status: string(nn.Node.Status), Interfaces: []NetworkInterfaceView{}}
		if nn.Info == nil {
			m.Nodes = append(m.Nodes, view)
			continue
		}
		view.Reachable = true
		view.Gateway = nn.Info.DefaultGateway
		view.DNSServers = nn.Info.DnsServers
		gw := net.ParseIP(nn.Info.DefaultGateway)
		for _, ifc := range nn.Info.Interfaces {
			addrs := ifc.Addresses
			if addrs == nil {
				addrs = []string{} // JSON null would crash clients that loop over it
			}
			view.Interfaces = append(view.Interfaces, NetworkInterfaceView{
				Name: ifc.Name, MAC: ifc.Mac, MTU: ifc.Mtu, Up: ifc.Up, Addresses: addrs,
				Kind: ifc.Kind, VLANID: ifc.VlanId, Parent: ifc.Parent, SpeedMbps: ifc.SpeedMbps,
			})
			if !ifc.Up || !onSegment(ifc.Kind) || (ifc.Kind == "bridge" && !bridgeOnLAN(ifc.Addresses, gw, nn.Node.IPAddress)) {
				continue
			}
			for _, addr := range ifc.Addresses {
				ip, ipnet, err := net.ParseCIDR(addr)
				if err != nil || ip.To4() == nil || ip.IsLinkLocalUnicast() {
					continue
				}
				id := ipnet.String()
				seg := segs[id]
				if seg == nil {
					seg = &NetworkSegment{ID: id, Kind: "lan", CIDR: id}
					segs[id] = seg
				}
				if ifc.Kind == "vlan" {
					seg.Kind, seg.VLANID = "vlan", ifc.VlanId
				}
				m.Links = append(m.Links, NetworkLink{
					From: fmt.Sprintf("node:%d", nn.Node.ID), To: id, Interface: ifc.Name,
					Address: addr, SpeedMbps: ifc.SpeedMbps, Tagged: ifc.Kind == "vlan",
				})
				if gw != nil && ipnet.Contains(gw) && ifc.Name == nn.Info.DefaultGatewayInterface {
					seg.Gateway = gw.String()
					dev := devs[gw.String()]
					if dev == nil {
						dev = &NetworkDevice{ID: "gw-" + gw.String(), Kind: "router", Name: "Gateway", IP: gw.String()}
						devs[gw.String()] = dev
					}
					for _, nb := range nn.Info.Neighbors {
						if nb.Ip == gw.String() {
							dev.MAC = nb.Mac
						}
					}
				}
			}
		}
		m.Nodes = append(m.Nodes, view)
	}

	for _, seg := range segs {
		m.Segments = append(m.Segments, *seg)
	}
	sort.Slice(m.Segments, func(i, j int) bool { return m.Segments[i].ID < m.Segments[j].ID })
	for _, dev := range devs {
		m.Devices = append(m.Devices, *dev)
		for _, seg := range m.Segments {
			if seg.Gateway == dev.IP {
				m.Links = append(m.Links, NetworkLink{From: "device:" + dev.ID, To: seg.ID})
			}
		}
	}
	sort.Slice(m.Devices, func(i, j int) bool { return m.Devices[i].ID < m.Devices[j].ID })
	return m
}

// bridgeOnLAN reports whether a Linux bridge carries the machine's own network
// (it holds the node's address, or its subnet contains the default gateway), as
// opposed to a container bridge such as docker0, br-<id> or cni0, whose
// subnets exist only inside the host.
func bridgeOnLAN(addresses []string, gw net.IP, nodeIP string) bool {
	for _, addr := range addresses {
		ip, ipnet, err := net.ParseCIDR(addr)
		if err != nil {
			continue
		}
		if ip.String() == nodeIP || (gw != nil && ipnet.Contains(gw)) {
			return true
		}
	}
	return false
}
