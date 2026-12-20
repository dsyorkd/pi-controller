package models

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// Kinds of object a user can place on the network canvas.
const (
	NetObjRouter   = "router"
	NetObjSwitch   = "switch"
	NetObjFirewall = "firewall"
	NetObjVLAN     = "vlan"
	NetObjSubnet   = "subnet"
	NetObjLB       = "lb"      // load balancer, config.type says which
	NetObjSDN      = "sdn"     // overlay / CNI, config.type says which
	NetObjService  = "service" // an app or workload placed on the map
)

// NetworkObjectKinds lists every valid kind.
var NetworkObjectKinds = map[string]bool{
	NetObjRouter: true, NetObjSwitch: true, NetObjFirewall: true, NetObjVLAN: true,
	NetObjSubnet: true, NetObjLB: true, NetObjSDN: true, NetObjService: true,
}

// JSONMap is a free-form settings object stored as JSON text.
type JSONMap map[string]any

// Value stores the map as JSON text.
func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

// Scan reads the map back from text or bytes.
func (m *JSONMap) Scan(src any) error {
	var raw []byte
	switch v := src.(type) {
	case nil:
		*m = JSONMap{}
		return nil
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return fmt.Errorf("cannot scan %T into JSONMap", src)
	}
	if len(raw) == 0 {
		*m = JSONMap{}
		return nil
	}
	return json.Unmarshal(raw, m)
}

// NetworkObject is something the user placed on the network canvas: a router,
// VLAN, load balancer, overlay or service. Objects are drafts (Proposed) until
// the user saves the plan. Slice 2 only records them; nothing is changed on any
// node.
type NetworkObject struct {
	ID       uint    `json:"id" gorm:"primarykey"`
	Kind     string  `json:"kind" gorm:"not null"`
	Name     string  `json:"name" gorm:"not null"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	W        float64 `json:"w"`
	H        float64 `json:"h"`
	ParentID *uint   `json:"parent_id,omitempty" gorm:"column:parent_id"` // group it sits in (VLAN, subnet)
	// Links are what it connects to: "node:<id>" or "obj:<id>".
	Links     JSONList  `json:"links" gorm:"type:text"`
	Config    JSONMap   `json:"config" gorm:"type:text"`
	Proposed  bool      `json:"proposed" gorm:"not null;default:true"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// JSONList is a list of strings stored as JSON text.
type JSONList []string

// Value stores the list as JSON text.
func (l JSONList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal(l)
	return string(b), err
}

// Scan reads the list back from text or bytes.
func (l *JSONList) Scan(src any) error {
	var raw []byte
	switch v := src.(type) {
	case nil:
		*l = JSONList{}
		return nil
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return fmt.Errorf("cannot scan %T into JSONList", src)
	}
	if len(raw) == 0 {
		*l = JSONList{}
		return nil
	}
	return json.Unmarshal(raw, l)
}
