package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProxmoxInventory is what a read-only look at a Proxmox cluster found.
type ProxmoxInventory struct {
	Hosts  []ProxmoxHost  `json:"hosts"`
	Guests []ProxmoxGuest `json:"guests"`
	// Truncated says some guests' network cards were not read: there are more
	// guests than the read limit, or the read ran out of time and finishes on the
	// next look.
	Truncated bool `json:"truncated,omitempty"`
}

// ProxmoxHost is one Proxmox node (a physical machine running guests).
type ProxmoxHost struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	IP     string `json:"ip,omitempty"`
	CPUs   int    `json:"cpus,omitempty"`
	// MemoryBytes is the host's memory.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	// NetworkKnown is false until the host's bridges and VLANs have been read.
	NetworkKnown bool            `json:"network_known"`
	Bridges      []ProxmoxBridge `json:"bridges"`
}

// ProxmoxBridge is a bridge, bond or VLAN interface on a host.
type ProxmoxBridge struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"` // bridge, OVSBridge, bond or vlan
	CIDR      string   `json:"cidr,omitempty"`
	Gateway   string   `json:"gateway,omitempty"`
	Ports     []string `json:"ports"`
	VLANAware bool     `json:"vlan_aware,omitempty"`
	VLANID    int      `json:"vlan_id,omitempty"`
	Active    bool     `json:"active"`
}

// ProxmoxGuest is a virtual machine or a container.
type ProxmoxGuest struct {
	VMID        int    `json:"vmid"`
	Name        string `json:"name"`
	Kind        string `json:"kind"` // vm or ct
	Node        string `json:"node"`
	Status      string `json:"status"`
	Template    bool   `json:"template,omitempty"`
	CPUs        int    `json:"cpus,omitempty"`
	MemoryBytes int64  `json:"memory_bytes,omitempty"`
	// NICsKnown is false until the guest's configuration has been read.
	NICsKnown bool         `json:"nics_known"`
	NICs      []ProxmoxNIC `json:"nics"`
}

// ProxmoxNIC is one network card of a guest, as configured.
type ProxmoxNIC struct {
	Name   string `json:"name"` // net0, net1, ...
	Model  string `json:"model,omitempty"`
	MAC    string `json:"mac,omitempty"`
	Bridge string `json:"bridge,omitempty"`
	VLAN   int    `json:"vlan,omitempty"`
	// IP is a static address from a container's configuration. A virtual
	// machine's address is only known to its guest agent, which is not read.
	IP string `json:"ip,omitempty"`
}

type proxmoxGuestDetail struct {
	at   time.Time
	nics []ProxmoxNIC
}

type proxmoxHostDetail struct {
	at      time.Time
	ip      string
	bridges []ProxmoxBridge
}

// pveNum reads a number that Proxmox sends as a number, a numeric string or a
// boolean, depending on the field and the version.
type pveNum int64

func (n *pveNum) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	switch s {
	case "true":
		*n = 1
		return nil
	case "", "false", "null":
		*n = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		*n = 0
		return nil //nolint:nilerr // a field that does not parse is treated as absent, not as a failed read
	}
	*n = pveNum(f)
	return nil
}

type pveResource struct {
	Type     string `json:"type"`
	Node     string `json:"node"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	VMID     pveNum `json:"vmid"`
	Template pveNum `json:"template"`
	MaxCPU   pveNum `json:"maxcpu"`
	MaxMem   pveNum `json:"maxmem"`
}

type pveNetIface struct {
	Iface       string `json:"iface"`
	Type        string `json:"type"`
	Active      pveNum `json:"active"`
	Address     string `json:"address"`
	CIDR        string `json:"cidr"`
	Netmask     string `json:"netmask"`
	Gateway     string `json:"gateway"`
	BridgePorts string `json:"bridge_ports"`
	OVSPorts    string `json:"ovs_ports"`
	Slaves      string `json:"slaves"`
	VLANAware   pveNum `json:"bridge_vlan_aware"`
	VLANID      pveNum `json:"vlan-id"`
}

var pveNetKey = regexp.MustCompile(`^net(\d+)$`)

// parseProxmoxNIC reads one "netN" line of a guest's configuration. A virtual
// machine writes "virtio=BC:24:11:00:00:01,bridge=vmbr0,tag=20,firewall=1"; a
// container writes "name=eth0,bridge=vmbr0,hwaddr=BC:24:11:00:00:02,ip=192.168.4.9/24,tag=20".
func parseProxmoxNIC(key, line string) ProxmoxNIC {
	nic := ProxmoxNIC{Name: key}
	other := map[string]bool{"bridge": true, "firewall": true, "tag": true, "rate": true, "queues": true, "link_down": true, "mtu": true,
		"trunks": true, "macaddr": true, "hwaddr": true, "name": true, "ip": true, "ip6": true, "gw": true, "gw6": true, "type": true}
	for _, part := range strings.Split(line, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		k = strings.ToLower(k)
		switch k {
		case "bridge":
			nic.Bridge = v
		case "tag":
			nic.VLAN, _ = strconv.Atoi(v)
		case "macaddr", "hwaddr":
			nic.MAC = strings.ToLower(v)
		case "ip":
			if ip, _, err := net.ParseCIDR(v); err == nil && ip.To4() != nil {
				nic.IP = ip.String()
			}
		case "name":
			nic.Model = "veth" // a container's card is a veth pair; its in-container name is not needed
		default:
			if !other[k] && nic.MAC == "" && isMAC(v) { // the model is the key of the first part: virtio=MAC
				nic.Model, nic.MAC = k, strings.ToLower(v)
			}
		}
	}
	return nic
}

func isMAC(s string) bool {
	_, err := net.ParseMAC(s)
	return err == nil
}

// ipFromCIDR returns the address part of "192.168.4.20/24".
func ipFromCIDR(c string) string {
	if ip, _, err := net.ParseCIDR(c); err == nil {
		return ip.String()
	}
	return ""
}

func (w pveNetIface) toBridge() (ProxmoxBridge, bool) {
	switch w.Type {
	case "bridge", "OVSBridge", "bond", "OVSBond", "vlan":
	case "eth":
		if w.CIDR == "" && w.Address == "" {
			return ProxmoxBridge{}, false // a bare port of a bridge is shown by the bridge
		}
	default:
		return ProxmoxBridge{}, false
	}
	b := ProxmoxBridge{Name: w.Iface, Type: w.Type, CIDR: w.CIDR, Gateway: w.Gateway, Ports: []string{}, VLANAware: w.VLANAware != 0, VLANID: int(w.VLANID), Active: w.Active != 0}
	if b.CIDR == "" && w.Address != "" {
		if bits, ok := netmaskBits(w.Netmask); ok {
			b.CIDR = w.Address + "/" + strconv.Itoa(bits)
		}
	}
	for _, list := range []string{w.BridgePorts, w.OVSPorts, w.Slaves} {
		for _, port := range strings.Fields(list) {
			if port != "none" { // Proxmox writes "none" for a bridge with no port
				b.Ports = append(b.Ports, port)
			}
		}
	}
	return b, true
}

// netmaskBits turns "255.255.255.0" or "24" into 24.
func netmaskBits(m string) (int, bool) {
	if n, err := strconv.Atoi(m); err == nil && n >= 0 && n <= 32 {
		return n, true
	}
	if ip := net.ParseIP(m).To4(); ip != nil {
		ones, bits := net.IPMask(ip).Size()
		return ones, bits == 32
	}
	return 0, false
}

// hostAddress picks the address Proxmox is reached on: the one on the interface
// that carries the default gateway, else the first address.
func hostAddress(bridges []ProxmoxBridge) string {
	first := ""
	for _, b := range bridges {
		ip := ipFromCIDR(b.CIDR)
		if ip == "" {
			continue
		}
		if b.Gateway != "" {
			return ip
		}
		if first == "" {
			first = ip
		}
	}
	return first
}

// Inventory reads hosts and guests, reusing what it read recently. The list of
// guests is read every proxmoxListTTL; each guest's cards and each host's bridges
// are read once in proxmoxDetailTTL. A card or bridge that cannot be read leaves
// that guest or host marked unknown and does not fail the rest. force skips the
// reuse of the list (not of the details).
func (s *ProxmoxService) Inventory(ctx context.Context, force bool) (*ProxmoxInventory, error) {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	s.mu.Lock()
	if !force && s.cached != nil && time.Since(s.cacheAt) < proxmoxListTTL {
		inv := s.cached
		s.mu.Unlock()
		return inv, nil
	}
	gen := s.gen
	s.mu.Unlock()

	c, err := s.client()
	if err != nil {
		return nil, err
	}
	var res []pveResource
	if err := c.get(ctx, "/cluster/resources", &res); err != nil {
		return nil, err
	}
	inv := &ProxmoxInventory{Hosts: []ProxmoxHost{}, Guests: []ProxmoxGuest{}}
	for _, r := range res {
		switch r.Type {
		case "node":
			inv.Hosts = append(inv.Hosts, ProxmoxHost{Name: r.Node, Status: r.Status, CPUs: int(r.MaxCPU), MemoryBytes: int64(r.MaxMem), Bridges: []ProxmoxBridge{}})
		case "qemu", "lxc":
			kind := "vm"
			if r.Type == "lxc" {
				kind = "ct"
			}
			inv.Guests = append(inv.Guests, ProxmoxGuest{VMID: int(r.VMID), Name: r.Name, Kind: kind, Node: r.Node, Status: r.Status, Template: r.Template != 0,
				CPUs: int(r.MaxCPU), MemoryBytes: int64(r.MaxMem), NICs: []ProxmoxNIC{}})
		}
	}
	sort.Slice(inv.Hosts, func(i, j int) bool { return inv.Hosts[i].Name < inv.Hosts[j].Name })
	sort.Slice(inv.Guests, func(i, j int) bool { return inv.Guests[i].VMID < inv.Guests[j].VMID })

	certErr := s.readDetails(ctx, c, inv, gen)

	if certErr != nil {
		return nil, certErr
	}
	s.mu.Lock()
	if s.gen == gen {
		s.cached, s.cacheAt = inv, time.Now()
	}
	s.mu.Unlock()
	return inv, nil
}

// readDetails fills in bridges and cards, from the reuse cache or from the server.
// It stops quietly when ctx ends: what was read is kept for the next look.
func (s *ProxmoxService) readDetails(ctx context.Context, c *proxmoxClient, inv *ProxmoxInventory, gen int) error {
	type job struct {
		run func(context.Context) error
	}
	var jobs []job
	now := time.Now()
	var certErr error
	var certMu sync.Mutex

	s.mu.Lock()
	for i := range inv.Hosts {
		h := &inv.Hosts[i]
		if d, ok := s.hosts[h.Name]; ok && (now.Sub(d.at) < proxmoxDetailTTL || h.Status != "online") {
			h.IP, h.Bridges, h.NetworkKnown = d.ip, d.bridges, true
			continue
		}
		if h.Status != "online" {
			continue
		}
		jobs = append(jobs, job{run: func(ctx context.Context) error {
			var ifs []pveNetIface
			if err := c.get(ctx, "/nodes/"+url.PathEscape(h.Name)+"/network", &ifs); err != nil {
				return err
			}
			bridges := []ProxmoxBridge{}
			for _, w := range ifs {
				if b, ok := w.toBridge(); ok {
					bridges = append(bridges, b)
				}
			}
			d := proxmoxHostDetail{at: time.Now(), ip: hostAddress(bridges), bridges: bridges}
			s.storeHost(gen, h.Name, d)
			h.IP, h.Bridges, h.NetworkKnown = d.ip, d.bridges, true
			return nil
		}})
	}
	read := 0
	for i := range inv.Guests {
		g := &inv.Guests[i]
		if g.Template {
			continue
		}
		key := g.Node + "/" + g.Kind + "/" + strconv.Itoa(g.VMID)
		if d, ok := s.guests[key]; ok && now.Sub(d.at) < proxmoxDetailTTL {
			g.NICs, g.NICsKnown = d.nics, true
			continue
		}
		if read++; read > proxmoxMaxGuests {
			inv.Truncated = true
			continue
		}
		path := "/nodes/" + url.PathEscape(g.Node) + "/qemu/" + strconv.Itoa(g.VMID) + "/config"
		if g.Kind == "ct" {
			path = "/nodes/" + url.PathEscape(g.Node) + "/lxc/" + strconv.Itoa(g.VMID) + "/config"
		}
		jobs = append(jobs, job{run: func(ctx context.Context) error {
			var cfg map[string]json.RawMessage
			if err := c.get(ctx, path, &cfg); err != nil {
				return err
			}
			nics := []ProxmoxNIC{}
			for k, raw := range cfg {
				if !pveNetKey.MatchString(k) {
					continue
				}
				var line string
				if json.Unmarshal(raw, &line) == nil {
					nics = append(nics, parseProxmoxNIC(k, line))
				}
			}
			sort.Slice(nics, func(i, j int) bool { return nics[i].Name < nics[j].Name })
			s.storeGuest(gen, key, proxmoxGuestDetail{at: time.Now(), nics: nics})
			g.NICs, g.NICsKnown = nics, true
			return nil
		}})
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	sem := make(chan struct{}, proxmoxWorkers)
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			err := j.run(ctx)
			var ce *ProxmoxCertError
			if errors.As(err, &ce) {
				certMu.Lock()
				certErr = ce
				certMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if certErr != nil {
		return certErr
	}
	for i := range inv.Guests {
		if g := inv.Guests[i]; !g.Template && !g.NICsKnown {
			inv.Truncated = true // a read that failed or ran out of time is retried at the next look
			break
		}
	}
	return nil
}

func (s *ProxmoxService) storeHost(gen int, name string, d proxmoxHostDetail) {
	s.mu.Lock()
	if s.gen == gen {
		s.hosts[name] = d
	}
	s.mu.Unlock()
}

func (s *ProxmoxService) storeGuest(gen int, key string, d proxmoxGuestDetail) {
	s.mu.Lock()
	if s.gen == gen {
		s.guests[key] = d
	}
	s.mu.Unlock()
}

// Describe is a one-line summary for the settings screen's test button.
func (inv *ProxmoxInventory) Describe() string {
	vms, cts := 0, 0
	for _, g := range inv.Guests {
		if g.Template {
			continue
		}
		if g.Kind == "ct" {
			cts++
		} else {
			vms++
		}
	}
	return fmt.Sprintf("%d hosts, %d virtual machines, %d containers", len(inv.Hosts), vms, cts)
}
