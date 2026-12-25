package services

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// SuggestRequest asks for sensible defaults for an object the user is about to
// add to the canvas. Type narrows kinds that have flavours (lb, sdn, service).
type SuggestRequest struct {
	Kind     string `json:"kind"`
	Type     string `json:"type,omitempty"`
	ParentID *uint  `json:"parent_id,omitempty"`
}

// SuggestCheck is one plain-language check shown in the modal.
type SuggestCheck struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// SuggestOption is a choice the modal offers, with the engine's recommendation.
type SuggestOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Recommended bool   `json:"recommended,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// NodeFit says whether a service can run on a node and why not.
type NodeFit struct {
	NodeID uint   `json:"node_id"`
	Name   string `json:"name"`
	Fits   bool   `json:"fits"`
	Reason string `json:"reason"`
}

// Suggestion is what the modal pre-fills. Every value can be changed.
type Suggestion struct {
	Name    string          `json:"name"`
	Config  models.JSONMap  `json:"config"`
	Notes   []string        `json:"notes,omitempty"`
	Checks  []SuggestCheck  `json:"checks,omitempty"`
	Options []SuggestOption `json:"options,omitempty"`
	Fits    []NodeFit       `json:"fits,omitempty"`
}

// serviceMinMemory is the RAM an app needs, in MiB, before we call a node a fit.
var serviceMinMemory = map[string]int64{"pihole": 256, "mariadb": 512, "wordpress": 512, "loadbalancer": 64, "nodeexporter": 32, "prometheus": 256, "grafana": 256, "fileserver": 128, "gitea": 256}

// SuggestInput is everything Suggest looks at; it is pure so it can be tested.
type SuggestInput struct {
	Map     *NetworkMap
	Objects []models.NetworkObject
	Nodes   []models.Node
}

// knownCIDRs lists every network already discovered or drawn, so new ones
// do not overlap them.
func (in SuggestInput) knownCIDRs() []*net.IPNet {
	var out []*net.IPNet
	add := func(c string) {
		if _, n, err := net.ParseCIDR(c); err == nil {
			out = append(out, n)
		}
	}
	if in.Map != nil {
		for _, s := range in.Map.Segments {
			add(s.CIDR)
		}
	}
	for _, o := range in.Objects {
		if c, ok := o.Config["cidr"].(string); ok {
			add(c)
		}
		if c, ok := o.Config["pod_cidr"].(string); ok {
			add(c)
		}
		if c, ok := o.Config["service_cidr"].(string); ok {
			add(c)
		}
	}
	return out
}

func overlaps(a *net.IPNet, list []*net.IPNet) bool {
	for _, b := range list {
		if a.Contains(b.IP) || b.Contains(a.IP) {
			return true
		}
	}
	return false
}

func (in SuggestInput) usedVLANs() map[int]bool {
	used := map[int]bool{}
	if in.Map != nil {
		for _, s := range in.Map.Segments {
			if s.VLANID != 0 {
				used[int(s.VLANID)] = true
			}
		}
	}
	for _, o := range in.Objects {
		if v, ok := o.Config["vlan_id"].(float64); ok {
			used[int(v)] = true
		}
		if v, ok := o.Config["vlan_id"].(int); ok {
			used[v] = true
		}
	}
	return used
}

// nextFreeCIDR returns the first 10.X.0.0/24 that overlaps nothing known.
func nextFreeCIDR(known []*net.IPNet) string {
	for x := 10; x < 250; x++ {
		_, n, _ := net.ParseCIDR(fmt.Sprintf("10.%d.0.0/24", x))
		if !overlaps(n, known) {
			return n.String()
		}
	}
	return ""
}

// Suggest returns defaults, options and checks for adding an object of a kind.
func Suggest(in SuggestInput, req SuggestRequest) (*Suggestion, error) {
	if !models.NetworkObjectKinds[req.Kind] {
		return nil, fmt.Errorf("%w: unknown kind %q", ErrInvalidInput, req.Kind)
	}
	switch req.Kind {
	case models.NetObjVLAN:
		return suggestVLAN(in), nil
	case models.NetObjSubnet:
		cidr := nextFreeCIDR(in.knownCIDRs())
		return &Suggestion{Name: "subnet-" + strings.Split(cidr, ".")[1], Config: models.JSONMap{"cidr": cidr},
			Checks: []SuggestCheck{{OK: cidr != "", Text: "Doesn't overlap any network we know about"}}}, nil
	case models.NetObjLB:
		return suggestLB(in, req), nil
	case models.NetObjSDN:
		return suggestSDN(in, req), nil
	case models.NetObjService:
		return suggestService(in, req), nil
	case models.NetObjRouter:
		cfg := models.JSONMap{}
		s := &Suggestion{Name: "router", Config: cfg, Notes: []string{"Shown on the map but not configured by us unless you add an integration."}}
		if in.Map != nil && len(in.Map.Devices) > 0 {
			cfg["ip"] = in.Map.Devices[0].IP
			s.Notes = append(s.Notes, "Your nodes use "+in.Map.Devices[0].IP+" as their default gateway, so that is filled in.")
		}
		return s, nil
	case models.NetObjSwitch:
		return &Suggestion{Name: "switch", Config: models.JSONMap{"ports": 8, "vlan_aware": true},
			Notes: []string{"For VLANs the switch must be VLAN-aware (802.1Q). Unmanaged switches pass traffic but can't tag it."}}, nil
	default: // firewall
		return &Suggestion{Name: "firewall", Config: models.JSONMap{}}, nil
	}
}

func suggestVLAN(in SuggestInput) *Suggestion {
	used := in.usedVLANs()
	id := 10
	for used[id] {
		id += 10
	}
	cidr := nextFreeCIDR(in.knownCIDRs())
	gw := ""
	if ip, _, err := net.ParseCIDR(cidr); err == nil {
		if ip4 := ip.To4(); ip4 != nil {
			ip4[3] = 1
			gw = ip4.String()
		}
	}
	return &Suggestion{
		Name:   fmt.Sprintf("vlan-%d", id),
		Config: models.JSONMap{"vlan_id": id, "cidr": cidr, "gateway": gw, "dhcp": false},
		Checks: []SuggestCheck{
			{OK: !used[id], Text: fmt.Sprintf("VLAN id %d isn't used anywhere we can see", id)},
			{OK: cidr != "", Text: "Address range doesn't overlap any network we know about"},
		},
		Notes: []string{"The switch ports your nodes plug into must carry this VLAN (tagged), or the nodes won't see it."},
	}
}

func suggestLB(in SuggestInput, req SuggestRequest) *Suggestion {
	typ := req.Type
	if typ == "" {
		typ = "metallb-l2"
	}
	s := &Suggestion{Name: "lb-" + strings.ReplaceAll(typ, "-", ""), Config: models.JSONMap{"type": typ}}
	s.Options = []SuggestOption{
		{Value: "metallb-l2", Label: "MetalLB (L2/ARP)", Recommended: true, Reason: "Works with any switch when your nodes share one subnet."},
		{Value: "metallb-bgp", Label: "MetalLB (BGP)", Reason: "Needs a router that speaks BGP."},
		{Value: "kube-vip", Label: "kube-vip", Reason: "Light; also gives a floating address for HA control planes."},
		{Value: "ingress", Label: "Ingress (Traefik/NGINX)", Reason: "HTTP/HTTPS routing by hostname; pair it with an address pool."},
		{Value: "haproxy", Label: "HAProxy node", Reason: "A dedicated node balancing TCP/HTTP."},
		{Value: "keepalived", Label: "Keepalived VIP", Reason: "A floating address that moves between nodes."},
	}
	seg := in.targetSegment(req.ParentID)
	if seg == "" || (typ != "metallb-l2" && typ != "metallb-bgp" && typ != "kube-vip") {
		return s
	}
	_, n, err := net.ParseCIDR(seg)
	if err != nil {
		return s
	}
	base := n.IP.To4()
	lo := net.IPv4(base[0], base[1], base[2], 200)
	hi := net.IPv4(base[0], base[1], base[2], 220)
	s.Config["network"], s.Config["pool_start"], s.Config["pool_end"] = seg, lo.String(), hi.String()
	clash := ""
	var onSeg, offSeg []string
	if in.Map != nil {
		for _, nd := range in.Map.Nodes {
			attached := false
			for _, ifc := range nd.Interfaces {
				for _, a := range ifc.Addresses {
					ip, ipn, err := net.ParseCIDR(a)
					if err != nil {
						continue
					}
					if ipn.String() == seg {
						attached = true
					}
					if ip4 := ip.To4(); ip4 != nil && ip4[3] >= 200 && ip4[3] <= 220 && n.Contains(ip) {
						clash = nd.Name
					}
				}
			}
			if attached {
				onSeg = append(onSeg, nd.Name)
			} else if nd.Reachable {
				offSeg = append(offSeg, nd.Name)
			}
		}
	}
	sort.Strings(onSeg)
	sort.Strings(offSeg)
	s.Config["announce_from"] = onSeg
	s.Checks = append(s.Checks, SuggestCheck{OK: clash == "", Text: "Address range doesn't overlap a node address"})
	if clash != "" {
		s.Checks[len(s.Checks)-1].Text = clash + " already uses an address in " + lo.String() + "–" + hi.String()
	}
	if len(offSeg) > 0 {
		s.Checks = append(s.Checks, SuggestCheck{OK: false, Text: strings.Join(offSeg, ", ") + " aren't on " + seg + " and won't announce these addresses"})
	}
	s.Notes = append(s.Notes, "Keep the range outside your router's DHCP pool so nothing else is handed these addresses.")
	return s
}

// targetSegment picks the subnet a new object belongs on: the group it was
// dropped into, else the subnet that has the gateway.
func (in SuggestInput) targetSegment(parent *uint) string {
	if parent != nil {
		for _, o := range in.Objects {
			if o.ID == *parent {
				if c, ok := o.Config["cidr"].(string); ok {
					return c
				}
			}
		}
	}
	if in.Map != nil {
		for _, s := range in.Map.Segments {
			if s.Gateway != "" {
				return s.CIDR
			}
		}
		if len(in.Map.Segments) > 0 {
			return in.Map.Segments[0].CIDR
		}
	}
	return ""
}

func suggestSDN(in SuggestInput, req SuggestRequest) *Suggestion {
	known := in.knownCIDRs()
	pod, svc := "10.42.0.0/16", "10.43.0.0/16"
	var checks []SuggestCheck
	for _, c := range []*string{&pod, &svc} {
		_, n, _ := net.ParseCIDR(*c)
		if overlaps(n, known) {
			checks = append(checks, SuggestCheck{OK: false, Text: *c + " overlaps a network you already have, pick another range"})
		}
	}
	if len(checks) == 0 {
		checks = append(checks, SuggestCheck{OK: true, Text: "Pod and service ranges don't overlap any network we know about"})
	}
	small := ""
	for _, nd := range in.Nodes {
		a := strings.ToLower(nd.Architecture)
		if a != "" && !strings.Contains(a, "64") && !strings.Contains(a, "aarch") {
			small = nd.Name
		}
	}
	cilium := SuggestOption{Value: "cilium", Label: "Cilium (eBPF)", Reason: "Fast, with flow visibility (Hubble). Needs 64-bit nodes and a recent kernel."}
	if small != "" {
		cilium.Reason = small + " is 32-bit, which Cilium doesn't support."
	}
	typ := req.Type
	if typ == "" {
		typ = "flannel-vxlan"
	}
	return &Suggestion{
		Name:   "overlay",
		Config: models.JSONMap{"type": typ, "pod_cidr": pod, "service_cidr": svc},
		Checks: checks,
		Options: []SuggestOption{
			{Value: "flannel-vxlan", Label: "Flannel (VXLAN)", Recommended: true, Reason: "K3s's default. Simple and works on any network."},
			{Value: "flannel-wireguard", Label: "Flannel (WireGuard)", Reason: "Encrypts node-to-node traffic; use across links you don't trust."},
			{Value: "calico", Label: "Calico", Reason: "Adds network policy and BGP."},
			cilium,
			{Value: "kube-ovn", Label: "Kube-OVN", Reason: "A fuller SDN: per-namespace subnets and VPC-style isolation."},
			{Value: "antrea", Label: "Antrea", Reason: "Open vSwitch based, with strong network policy."},
		},
		Notes: []string{"K3s can't swap its network plugin on a running cluster; this applies to new clusters."},
	}
}

func suggestService(in SuggestInput, req SuggestRequest) *Suggestion {
	app := req.Type
	if app == "" {
		app = "pihole"
	}
	need, known := serviceMinMemory[app]
	s := &Suggestion{Name: app, Config: models.JSONMap{"app": app}}
	for _, nd := range in.Nodes {
		fit := NodeFit{NodeID: nd.ID, Name: nd.Name, Fits: true, Reason: "Has what it needs"}
		switch {
		case nd.Status != models.NodeStatusReady:
			fit.Fits, fit.Reason = false, fmt.Sprintf("Node is %s, not ready", nd.Status)
		case known && nd.Memory > 0 && nd.Memory/(1024*1024) < need:
			fit.Fits, fit.Reason = false, fmt.Sprintf("Needs about %d MiB of RAM, has %d MiB", need, nd.Memory/(1024*1024))
		}
		s.Fits = append(s.Fits, fit)
	}
	sort.Slice(s.Fits, func(i, j int) bool { return s.Fits[i].Fits && !s.Fits[j].Fits })
	return s
}
