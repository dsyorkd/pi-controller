package services

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"sort"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// Changes to who holds the fleet's root key are recorded like the other things
// done in the fleet's name: who asked, which node, and how it ended. The record is
// written before the change (result "started") and settled after it ("ok" or
// "failed"), as a shared setting, so every node shows the same history. It holds
// the fingerprint of the node's public holder key and never any key material.

// They live under the shared "audit." prefix, so the clean-up that removes old
// shared audit records (node_audit_share.go) removes these too.
const caAuditPrefix = "audit.ca."

// CAAuditEntry is one recorded change.
type CAAuditEntry struct {
	At          time.Time `json:"at"`
	Actor       string    `json:"actor"`
	Action      string    `json:"action"` // holder.add, holder.remove
	Node        string    `json:"node"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	Result      string    `json:"result"` // started, ok, failed
	Detail      string    `json:"detail,omitempty"`
}

func caAuditKey(at time.Time, actor, action, node string) string {
	return fmt.Sprintf("%s%019d.%08x", caAuditPrefix, at.UnixNano(), crc32.ChecksumIEEE([]byte(actor+"|"+action+"|"+node)))
}

// auditCA writes the "started" record and returns what settles it. If the record
// cannot be written the change still goes ahead; the failure is logged by warn.
func (s *CAService) auditCA(actor, action, node, fingerprint string) func(error) {
	if actor == "" {
		actor = "unknown"
	}
	at := time.Now().UTC()
	key := caAuditKey(at, actor, action, node)
	e := CAAuditEntry{At: at, Actor: actor, Action: action, Node: node, Fingerprint: fingerprint, Result: "started"}
	write := func() {
		raw, err := json.Marshal(e)
		if err == nil {
			err = putSetting(s.db.DB(), s.repl, key, string(raw))
		}
		if err != nil && s.warn != nil {
			s.warn("Could not record a change of the root key's holders", err)
		}
	}
	write()
	return func(err error) {
		e.Result = "ok"
		if err != nil {
			e.Result, e.Detail = "failed", err.Error()
		}
		write()
	}
}

// CAAudit lists the recorded changes, newest first, up to limit.
func (s *CAService) CAAudit(limit int) []CAAuditEntry {
	var rows []models.Setting
	if err := s.db.DB().Where("key LIKE ?", caAuditPrefix+"%").Order("key DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]CAAuditEntry, 0, len(rows))
	for _, r := range rows {
		var e CAAuditEntry
		if json.Unmarshal([]byte(r.Value), &e) == nil {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}
