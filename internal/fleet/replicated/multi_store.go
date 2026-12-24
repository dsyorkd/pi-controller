package replicated

import (
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// part is one kind of shared record: the commands whose type starts with
// prefix go to store.
type part struct {
	name   string
	prefix string
	store  Store
}

// MultiStore is every shared record of the fleet. Restore applies the parts in
// the order listed, so records that point at others (clusters at nodes) come
// after the records they point at.
type MultiStore struct {
	parts []part
	db    *gorm.DB
}

// NewMultiStore builds the store for a node's database.
func NewMultiStore(db *gorm.DB) MultiStore {
	return MultiStore{db: db, parts: []part{
		{"settings", "setting.", SettingsStore{DB: db}},
		{"nodes", "node.", NodeStore{DB: db}},
		{"clusters", "cluster.", ClusterStore{DB: db}},
		{"join", "token.", JoinStore{DB: db}},
		{"users", "user.", UserStore{DB: db}},
		{"canvas", "canvas.", CanvasStore{DB: db}},
	}}
}

func (m MultiStore) forCommand(t string) (Store, bool) {
	// node.assign is a cluster membership change, so it lives with clusters.
	if t == CmdNodeAssign {
		return ClusterStore{DB: m.db}, true
	}
	if strings.HasPrefix(t, "request.") {
		return JoinStore{DB: m.db}, true
	}
	for _, p := range m.parts {
		if strings.HasPrefix(t, p.prefix) {
			return p.store, true
		}
	}
	return nil, false
}

// Apply sends a command to the store that owns its type.
func (m MultiStore) Apply(cmd Command) error {
	if cmd.Type == CmdImport {
		return m.Restore([]byte(cmd.Value))
	}
	st, ok := m.forCommand(cmd.Type)
	if !ok {
		return fmt.Errorf("unknown command %q", cmd.Type)
	}
	return st.Apply(cmd)
}

// Snapshot captures every shared record.
func (m MultiStore) Snapshot() ([]byte, error) {
	out := map[string]json.RawMessage{}
	for _, p := range m.parts {
		b, err := p.store.Snapshot()
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", p.name, err)
		}
		out[p.name] = b
	}
	// The format version of the node that took the snapshot: an older node
	// restoring it would silently drop the parts it does not know.
	v, err := json.Marshal(CommandVersion)
	if err != nil {
		return nil, err
	}
	out[snapshotVersionKey] = v
	return json.Marshal(out)
}

// Restore replaces every shared record with the snapshot's, atomically.
func (m MultiStore) Restore(data []byte) error {
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	return m.db.Transaction(func(tx *gorm.DB) error {
		for _, p := range NewMultiStore(tx).parts {
			raw, ok := snap[p.name]
			if !ok {
				continue // a snapshot from before this kind of record existed
			}
			if err := p.store.Restore(raw); err != nil {
				return fmt.Errorf("restore %s: %w", p.name, err)
			}
		}
		return nil
	})
}
