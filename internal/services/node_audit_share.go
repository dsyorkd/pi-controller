package services

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// The audit record of a change to a node is written on the serving node, before
// the change, and must not wait for the fleet: an admin action must not fail
// during a partition. With replication on, finished records are also shared
// afterwards, so the node page shows the same history whichever serving node it
// is opened on. Records that never finished stay local.

const (
	auditPrefix   = "audit."
	auditKeep     = 90 * 24 * time.Hour
	auditEvery    = time.Minute
	auditLookback = 24 * time.Hour
	// The clean-up scan reads every shared record, so it runs rarely, and on the
	// leader only: one node removing them is enough.
	auditPurgeEvery = time.Hour
)

// sharedAction is what is shared: a node action by the node's MAC address, not
// its local id, which differs from one serving node to the next.
type sharedAction struct {
	CreatedAt time.Time `json:"created_at"`
	Actor     string    `json:"actor"`
	NodeMAC   string    `json:"node_mac"`
	NodeName  string    `json:"node_name"`
	Area      string    `json:"area"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	Result    string    `json:"result"`
	Detail    string    `json:"detail,omitempty"`
}

func auditKey(mac string, created time.Time, actor string) string {
	return fmt.Sprintf("%s%s.%019d.%08x", auditPrefix, models.CanonicalMAC(mac), created.UnixNano(), crc32.ChecksumIEEE([]byte(actor)))
}

// auditShared remembers what this process has shared, so a pass only sends what changed.
type auditShared struct {
	mu        sync.Mutex
	sent      map[uint]string // local record id -> result already shared
	lastPurge time.Time
}

// SetGate limits the clean-up of old shared records to the node that leads.
func (s *NodeSystemService) SetGate(g LeaderGate) {
	s.shared.mu.Lock()
	s.gate = g
	s.shared.mu.Unlock()
}

// ShareActions shares finished audit records until ctx ends. It does nothing
// without replication.
func (s *NodeSystemService) ShareActions(ctx context.Context) {
	if s.repl == nil {
		return
	}
	go func() {
		t := time.NewTicker(auditEvery)
		defer t.Stop()
		for {
			s.shareActionsOnce(time.Now())
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (s *NodeSystemService) shareActionsOnce(now time.Time) {
	if s.repl == nil {
		return
	}
	var recs []models.NodeAction
	if err := s.db.DB().Where("result <> ? AND created_at > ?", models.NodeActionStarted, now.Add(-auditLookback)).Find(&recs).Error; err != nil {
		return
	}
	s.shared.mu.Lock()
	defer s.shared.mu.Unlock()
	if s.shared.sent == nil {
		s.shared.sent = map[uint]string{}
	}
	for _, r := range recs {
		if s.shared.sent[r.ID] == r.Result {
			continue
		}
		var n models.Node
		if s.db.DB().Select("mac_address").First(&n, r.NodeID).Error != nil || n.MACAddress == "" {
			continue
		}
		raw, err := json.Marshal(sharedAction{CreatedAt: r.CreatedAt.UTC(), Actor: r.Actor, NodeMAC: models.CanonicalMAC(n.MACAddress), NodeName: r.NodeName,
			Area: r.Area, Action: r.Action, Target: r.Target, Result: r.Result, Detail: r.Detail})
		if err != nil {
			continue
		}
		if err := putSetting(s.db.DB(), s.repl, auditKey(n.MACAddress, r.CreatedAt, r.Actor), string(raw)); err == nil {
			s.shared.sent[r.ID] = r.Result
		}
	}
	if s.gate.Open() && now.Sub(s.shared.lastPurge) >= auditPurgeEvery {
		s.shared.lastPurge = now
		s.purgeSharedActions(now)
	}
}

// purgeSharedActions removes shared records older than the retention.
func (s *NodeSystemService) purgeSharedActions(now time.Time) {
	var rows []models.Setting
	if err := s.db.DB().Select("key").Where("key LIKE ?", auditPrefix+"%").Find(&rows).Error; err != nil {
		return
	}
	var old []string
	for _, r := range rows {
		parts := strings.Split(r.Key, ".")
		if len(parts) < 3 {
			continue
		}
		ns, err := strconv.ParseInt(parts[len(parts)-2], 10, 64)
		if err == nil && time.Unix(0, ns).Before(now.Add(-auditKeep)) {
			old = append(old, r.Key)
		}
	}
	if len(old) > 0 {
		_ = deleteSettings(s.db.DB(), s.repl, old...)
	}
}

// withSharedActions adds the records other serving nodes shared about a node to
// the ones recorded here, newest first. A record both have is listed once.
func (s *NodeSystemService) withSharedActions(node *models.Node, local []models.NodeAction, limit int) []models.NodeAction {
	if s.repl == nil || node.MACAddress == "" {
		return local
	}
	var rows []models.Setting
	prefix := auditPrefix + models.CanonicalMAC(node.MACAddress) + "."
	if err := s.db.DB().Where("key LIKE ?", prefix+"%").Order("key DESC").Limit(limit).Find(&rows).Error; err != nil {
		return local
	}
	have := map[string]bool{}
	for _, l := range local {
		have[auditKey(node.MACAddress, l.CreatedAt, l.Actor)] = true
	}
	out := append([]models.NodeAction{}, local...)
	for _, r := range rows {
		if have[r.Key] {
			continue
		}
		var a sharedAction
		if json.Unmarshal([]byte(r.Value), &a) != nil {
			continue
		}
		out = append(out, models.NodeAction{
			ID: 1<<31 | uint(crc32.ChecksumIEEE([]byte(r.Key))&0x7fffffff), CreatedAt: a.CreatedAt, Actor: a.Actor, NodeID: node.ID, NodeName: a.NodeName,
			Area: a.Area, Action: a.Action, Target: a.Target, Result: a.Result, Detail: a.Detail,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
