package models

import (
	"net"

	"gorm.io/gorm"
)

// CanonicalMAC returns the one spelling used for a MAC address (lower case,
// colon separated). A string that is not a MAC address is returned unchanged.
func CanonicalMAC(mac string) string {
	if hw, err := net.ParseMAC(mac); err == nil && len(hw) == 6 {
		return hw.String()
	}
	return mac
}

// BeforeSave keeps MAC addresses in one spelling, whichever code path writes the
// node, so that matching a node by MAC address cannot be sidestepped by
// writing the address in upper case or with dashes.
func (n *Node) BeforeSave(tx *gorm.DB) error {
	if n.MACAddress != "" {
		n.MACAddress = CanonicalMAC(n.MACAddress)
	}
	if tx.Statement != nil && tx.Statement.Changed("mac_address") {
		if m, ok := tx.Statement.Dest.(map[string]interface{}); ok {
			if s, ok := m["mac_address"].(string); ok {
				tx.Statement.SetColumn("mac_address", CanonicalMAC(s))
			}
		}
	}
	return n.sealForWrite(tx)
}
