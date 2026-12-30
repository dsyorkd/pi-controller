package services

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// proxmoxMapBudget bounds how long one map build waits for Proxmox. A first
// read of a large cluster may not finish in it; what was read is kept and the
// next build carries on.
const proxmoxMapBudget = 8 * time.Second

// ProxmoxMapInfo says whether the Proxmox integration contributed to the map.
type ProxmoxMapInfo struct {
	Connected bool   `json:"connected"`
	Error     string `json:"error,omitempty"`
	// Partial says some guests' network cards are still being read.
	Partial bool `json:"partial,omitempty"`
}

// NetworkHypervisor is a machine that runs virtual machines and containers, as
// a hypervisor integration reports it.
type NetworkHypervisor struct {
	ID     string `json:"id"`   // pve:<name>
	Kind   string `json:"kind"` // proxmox
	Name   string `json:"name"`
	Status string `json:"status"`
	IP     string `json:"ip,omitempty"`
	// NodeID is the fleet node that is this host, when its address matches one.
	NodeID  uint                `json:"node_id,omitempty"`
	Bridges []NetworkHostBridge `json:"bridges"`
	Guests  []NetworkGuest      `json:"guests"`
}

// NetworkHostBridge is a bridge, bond or VLAN interface on a hypervisor.
type NetworkHostBridge struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	CIDR      string   `json:"cidr,omitempty"`
	Gateway   string   `json:"gateway,omitempty"`
	Ports     []string `json:"ports"`
	VLANAware bool     `json:"vlan_aware,omitempty"`
	VLANID    int      `json:"vlan_id,omitempty"`
	// Segment is the map segment the bridge's own address is on.
	Segment string `json:"segment,omitempty"`
}

// NetworkGuest is a virtual machine or container on a hypervisor.
type NetworkGuest struct {
	VMID        int    `json:"vmid"`
	Name        string `json:"name"`
	Kind        string `json:"kind"` // vm or ct
	Status      string `json:"status"`
	Template    bool   `json:"template,omitempty"`
	CPUs        int    `json:"cpus,omitempty"`
	MemoryBytes int64  `json:"memory_bytes,omitempty"`
	// NodeID is the fleet node this guest is, when one matches (by network card,
	// then address, then name). Match says which.
	NodeID    uint              `json:"node_id,omitempty"`
	Match     string            `json:"match,omitempty"`
	NICsKnown bool              `json:"nics_known"`
	NICs      []NetworkGuestNIC `json:"nics"`
}

// NetworkGuestNIC is one network card of a guest and where it sits.
type NetworkGuestNIC struct {
	Name   string `json:"name"`
	Model  string `json:"model,omitempty"`
	MAC    string `json:"mac,omitempty"`
	Bridge string `json:"bridge,omitempty"`
	VLAN   int    `json:"vlan,omitempty"`
	IP     string `json:"ip,omitempty"`
	// Segment is the map segment the card is on, when it can be worked out.
	Segment string `json:"segment,omitempty"`
}

// SetProxmox lets the map include hosts and guests from Proxmox.
func (s *NetworkService) SetProxmox(p *ProxmoxService) { s.pve = p }

// addProxmox folds Proxmox's inventory into the map when it is configured. A
// failure never breaks the map; it is reported in the map's proxmox section.
func (s *NetworkService) addProxmox(ctx context.Context, m *NetworkMap) {
	if s.pve == nil {
		return
	}
	st, err := s.pve.Status()
	if err != nil || !st.Configured {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, proxmoxMapBudget)
	defer cancel()
	inv, err := s.pve.Inventory(cctx, false)
	if err != nil {
		msg := "Could not read Proxmox"
		var ce *ProxmoxCertError
		switch {
		case errors.As(err, &ce):
			msg = "Proxmox's certificate is not trusted: check it in the Proxmox settings"
		case errors.Is(err, ErrProxmoxRejected):
			msg = "Proxmox rejected the API token"
		case errors.Is(err, ErrProxmoxUnreachable):
			msg = "Proxmox is unreachable"
		}
		m.Proxmox = &ProxmoxMapInfo{Error: msg}
		return
	}
	ApplyProxmox(m, inv)
}

// ApplyProxmox adds Proxmox hosts and guests to the map, ties a guest to the fleet
// node it is, and places cards and bridges on segments. Pure, so it is tested
// without a server.
func ApplyProxmox(m *NetworkMap, inv *ProxmoxInventory) {
	m.Proxmox = &ProxmoxMapInfo{Connected: true, Partial: inv.Truncated}
	m.Hypervisors = []NetworkHypervisor{}
	for _, h := range inv.Hosts {
		hv := NetworkHypervisor{ID: "pve:" + h.Name, Kind: "proxmox", Name: h.Name, Status: h.Status, IP: h.IP, Bridges: []NetworkHostBridge{}, Guests: []NetworkGuest{}}
		hv.NodeID, _ = matchNodeIP(m, hv.IP)
		bridgeSeg := map[string]string{}
		for _, b := range h.Bridges {
			hb := NetworkHostBridge{Name: b.Name, Type: b.Type, CIDR: b.CIDR, Gateway: b.Gateway, Ports: b.Ports, VLANAware: b.VLANAware, VLANID: b.VLANID}
			if ip := net.ParseIP(ipFromCIDR(b.CIDR)); ip != nil {
				hb.Segment = segmentFor(m, ip)
			}
			bridgeSeg[b.Name] = hb.Segment
			hv.Bridges = append(hv.Bridges, hb)
		}
		for _, g := range inv.Guests {
			if g.Node != h.Name {
				continue
			}
			ng := NetworkGuest{VMID: g.VMID, Name: g.Name, Kind: g.Kind, Status: g.Status, Template: g.Template, CPUs: g.CPUs, MemoryBytes: g.MemoryBytes, NICsKnown: g.NICsKnown, NICs: []NetworkGuestNIC{}}
			var macs, ips []string
			for _, n := range g.NICs {
				macs, ips = append(macs, n.MAC), append(ips, n.IP)
				ng.NICs = append(ng.NICs, NetworkGuestNIC{Name: n.Name, Model: n.Model, MAC: n.MAC, Bridge: n.Bridge, VLAN: n.VLAN, IP: n.IP})
			}
			if !g.Template {
				ng.NodeID, ng.Match = matchNodeBy(m, macs, ips, g.Name)
			}
			for i := range ng.NICs {
				ng.NICs[i].Segment = nicSegment(m, ng.NICs[i], ng.NodeID, bridgeSeg)
			}
			hv.Guests = append(hv.Guests, ng)
		}
		m.Hypervisors = append(m.Hypervisors, hv)
	}
}

// segmentFor returns the id of the map segment that contains ip, or "".
func segmentFor(m *NetworkMap, ip net.IP) string {
	for _, seg := range m.Segments {
		if _, n, err := net.ParseCIDR(seg.CIDR); err == nil && n.Contains(ip) {
			return seg.ID
		}
	}
	return ""
}

// matchNodeIP finds the fleet node with this address (one of its interfaces, or the
// address it was registered with).
func matchNodeIP(m *NetworkMap, ip string) (uint, bool) {
	if ip == "" {
		return 0, false
	}
	for _, n := range m.Nodes {
		if n.IPAddress == ip {
			return n.ID, true
		}
		for _, ifc := range n.Interfaces {
			for _, a := range ifc.Addresses {
				if strings.HasPrefix(a, ip+"/") {
					return n.ID, true
				}
			}
		}
	}
	return 0, false
}

// matchNodeBy ties a guest to a fleet node: a card with the same hardware address
// is the strongest sign, then a shared IP address, then the same name.
func matchNodeBy(m *NetworkMap, macs, ips []string, name string) (uint, string) {
	for _, mac := range macs {
		if mac == "" {
			continue
		}
		for _, n := range m.Nodes {
			for _, ifc := range n.Interfaces {
				if strings.EqualFold(ifc.MAC, mac) {
					return n.ID, "mac"
				}
			}
		}
	}
	for _, ip := range ips {
		if id, ok := matchNodeIP(m, ip); ok {
			return id, "ip"
		}
	}
	if name != "" {
		for _, n := range m.Nodes {
			if strings.EqualFold(n.Name, name) {
				return n.ID, "name"
			}
		}
	}
	return 0, ""
}

// nicSegment works out which segment a guest's card is on: by its own address,
// by the address of the fleet node's card with the same hardware address, by its
// VLAN tag, and last by the bridge it plugs into.
func nicSegment(m *NetworkMap, nic NetworkGuestNIC, nodeID uint, bridgeSeg map[string]string) string {
	if ip := net.ParseIP(nic.IP); ip != nil {
		if id := segmentFor(m, ip); id != "" {
			return id
		}
	}
	if nodeID != 0 && nic.MAC != "" {
		for _, n := range m.Nodes {
			if n.ID != nodeID {
				continue
			}
			for _, ifc := range n.Interfaces {
				if !strings.EqualFold(ifc.MAC, nic.MAC) {
					continue
				}
				for _, a := range ifc.Addresses {
					if ip, _, err := net.ParseCIDR(a); err == nil && ip.To4() != nil && !ip.IsLinkLocalUnicast() {
						if id := segmentFor(m, ip); id != "" {
							return id
						}
					}
				}
			}
		}
	}
	if nic.VLAN != 0 {
		for _, seg := range m.Segments {
			if seg.Kind == "vlan" && int(seg.VLANID) == nic.VLAN {
				return seg.ID
			}
		}
		return ""
	}
	return bridgeSeg[nic.Bridge]
}
