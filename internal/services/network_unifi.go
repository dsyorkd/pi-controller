package services

import (
	"context"
	"errors"
	"net"
	"sort"
)

// addUnifi folds UniFi's inventory into the map when it is configured. A
// failure never breaks the map; it is reported in the map's unifi section.
func (s *NetworkService) addUnifi(ctx context.Context, m *NetworkMap) {
	if s.unifi == nil {
		return
	}
	st, err := s.unifi.Status()
	if err != nil || !st.Configured {
		return
	}
	inv, err := s.unifi.Inventory(ctx, false)
	if err != nil {
		msg := "Could not read UniFi"
		switch {
		case errors.Is(err, ErrUnifiRejected):
			msg = "UniFi rejected the API key"
		case errors.Is(err, ErrUnifiUnreachable):
			msg = "UniFi console is unreachable"
		}
		m.Unifi = &UnifiMapInfo{Error: msg}
		return
	}
	ApplyUnifi(m, inv)
}

// ApplyUnifi adds UniFi devices to the map, upgrades an inferred gateway when
// UniFi knows the same address, and names segments after UniFi networks. Pure,
// so it is tested without a console.
func ApplyUnifi(m *NetworkMap, inv *UnifiInventory) {
	m.Unifi = &UnifiMapInfo{Connected: true, Site: inv.Site}
	byIP := map[string]int{}
	for i, d := range m.Devices {
		byIP[d.IP] = i
	}
	for _, ud := range inv.Devices {
		dev := NetworkDevice{
			ID: "unifi-" + ud.ID, Kind: ud.Kind, Name: ud.Name, IP: ud.IP, MAC: ud.MAC,
			Model: ud.Model, State: ud.State, Source: "unifi",
		}
		if i, ok := byIP[ud.IP]; ok && ud.IP != "" {
			dev.ID = m.Devices[i].ID // keep links that already point at the gateway
			m.Devices[i] = dev
			continue
		}
		m.Devices = append(m.Devices, dev)
		byIP[ud.IP] = len(m.Devices) - 1
		if ip := net.ParseIP(ud.IP); ip != nil {
			for _, seg := range m.Segments {
				if _, n, err := net.ParseCIDR(seg.CIDR); err == nil && n.Contains(ip) {
					m.Links = append(m.Links, NetworkLink{From: "device:" + dev.ID, To: seg.ID})
					break
				}
			}
		}
	}
	sort.Slice(m.Devices, func(i, j int) bool { return m.Devices[i].ID < m.Devices[j].ID })

	for i := range m.Segments {
		seg := &m.Segments[i]
		for _, n := range inv.Networks {
			if (seg.Kind == "vlan" && int(seg.VLANID) == n.VLANID) || (seg.Kind == "lan" && n.VLANID == 1) {
				seg.Name = n.Name
				break
			}
		}
	}
}
