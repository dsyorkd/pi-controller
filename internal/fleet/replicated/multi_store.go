package replicated

import (
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// MultiStore is the fleet's shared records: settings and node identities.
type MultiStore struct {
	Settings SettingsStore
	Nodes    NodeStore
}

// NewMultiStore builds the store for a node's database.
func NewMultiStore(db *gorm.DB) MultiStore {
	return MultiStore{Settings: SettingsStore{DB: db}, Nodes: NodeStore{DB: db}}
}

// Apply sends a command to the store that owns its type.
func (m MultiStore) Apply(cmd Command) error {
	switch {
	case strings.HasPrefix(cmd.Type, "setting."):
		return m.Settings.Apply(cmd)
	case strings.HasPrefix(cmd.Type, "node."):
		return m.Nodes.Apply(cmd)
	default:
		return fmt.Errorf("unknown command %q", cmd.Type)
	}
}

type multiSnapshot struct {
	Settings json.RawMessage `json:"settings"`
	Nodes    json.RawMessage `json:"nodes"`
}

// Snapshot captures every shared record.
func (m MultiStore) Snapshot() ([]byte, error) {
	settings, err := m.Settings.Snapshot()
	if err != nil {
		return nil, err
	}
	nodes, err := m.Nodes.Snapshot()
	if err != nil {
		return nil, err
	}
	return json.Marshal(multiSnapshot{Settings: settings, Nodes: nodes})
}

// Restore replaces every shared record with the snapshot's, atomically.
func (m MultiStore) Restore(data []byte) error {
	var snap multiSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	return m.Settings.DB.Transaction(func(tx *gorm.DB) error {
		if err := (SettingsStore{DB: tx}).Restore(snap.Settings); err != nil {
			return err
		}
		return NodeStore{DB: tx}.Restore(snap.Nodes)
	})
}
