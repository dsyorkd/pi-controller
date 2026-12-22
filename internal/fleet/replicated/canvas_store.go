package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// nodeLinkPrefix names a node in a replicated link by its MAC address, because
// local node IDs differ between machines. Locally a link reads "node:<id>".
const nodeLinkPrefix = "node:mac:"

// ObjectRecord is one object on the network canvas. Objects keep the same ID on
// every node: the proposer chooses it, and the log makes it final.
type ObjectRecord struct {
	ID        uint           `json:"id"`
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	X         float64        `json:"x"`
	Y         float64        `json:"y"`
	W         float64        `json:"w"`
	H         float64        `json:"h"`
	ParentID  *uint          `json:"parent_id,omitempty"`
	Links     []string       `json:"links,omitempty"`
	Config    map[string]any `json:"config,omitempty"`
	Proposed  bool           `json:"proposed,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// CanvasStore keeps the network canvas. Every change replaces the whole canvas,
// so two nodes always agree on it; the last change in the log wins.
type CanvasStore struct{ DB *gorm.DB }

// Apply runs canvas.set.
func (s CanvasStore) Apply(cmd Command) error {
	if cmd.Type != CmdCanvasSet {
		return fmt.Errorf("unknown canvas command %q", cmd.Type)
	}
	return s.replace(cmd.Canvas)
}

// replace swaps the canvas for objects, turning node links into local IDs.
func (s CanvasStore) replace(objects []ObjectRecord) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("1 = 1").Delete(&models.NetworkObject{}).Error; err != nil {
			return err
		}
		idByMAC, err := nodeIDsByMAC(tx)
		if err != nil {
			return err
		}
		for _, o := range objects {
			row := models.NetworkObject{
				ID: o.ID, Kind: o.Kind, Name: o.Name, X: o.X, Y: o.Y, W: o.W, H: o.H, ParentID: o.ParentID,
				Links: localLinks(o.Links, idByMAC), Config: models.JSONMap(o.Config), Proposed: o.Proposed,
				CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt,
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			// The column defaults to true, which a false value would get on
			// create, so a saved object is set explicitly.
			if !o.Proposed {
				if err := tx.Model(&models.NetworkObject{}).Where("id = ?", o.ID).UpdateColumn("proposed", false).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func nodeIDsByMAC(tx *gorm.DB) (map[string]uint, error) {
	var nodes []models.Node
	if err := tx.Select("id", "mac_address").Find(&nodes).Error; err != nil {
		return nil, err
	}
	out := make(map[string]uint, len(nodes))
	for _, n := range nodes {
		out[n.MACAddress] = n.ID
	}
	return out, nil
}

// localLinks maps "node:mac:<mac>" to "node:<id>". A link to a node this
// machine does not know is dropped.
func localLinks(links []string, idByMAC map[string]uint) models.JSONList {
	out := models.JSONList{}
	for _, l := range links {
		mac, ok := strings.CutPrefix(l, nodeLinkPrefix)
		if !ok {
			out = append(out, l)
			continue
		}
		if id, known := idByMAC[mac]; known {
			out = append(out, "node:"+strconv.FormatUint(uint64(id), 10))
		}
	}
	return out
}

// SharedLinks maps "node:<id>" to "node:mac:<mac>" so a link means the same
// node everywhere. Links the machine cannot place are dropped.
func SharedLinks(links []string, macByID map[uint]string) []string {
	out := make([]string, 0, len(links))
	for _, l := range links {
		raw, ok := strings.CutPrefix(l, "node:")
		if !ok || strings.HasPrefix(l, nodeLinkPrefix) {
			out = append(out, l)
			continue
		}
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			continue
		}
		if mac, known := macByID[uint(id)]; known {
			out = append(out, nodeLinkPrefix+mac)
		}
	}
	return out
}

// Snapshot returns the canvas.
func (s CanvasStore) Snapshot() ([]byte, error) {
	var rows []models.NetworkObject
	if err := s.DB.Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	var nodes []models.Node
	if err := s.DB.Select("id", "mac_address").Find(&nodes).Error; err != nil {
		return nil, err
	}
	macByID := make(map[uint]string, len(nodes))
	for _, n := range nodes {
		macByID[n.ID] = n.MACAddress
	}
	out := make([]ObjectRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, ObjectRecord{
			ID: r.ID, Kind: r.Kind, Name: r.Name, X: r.X, Y: r.Y, W: r.W, H: r.H, ParentID: r.ParentID,
			Links: SharedLinks(r.Links, macByID), Config: r.Config, Proposed: r.Proposed,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		})
	}
	return json.Marshal(out)
}

// Restore replaces the canvas with a snapshot's.
func (s CanvasStore) Restore(data []byte) error {
	var objects []ObjectRecord
	if len(data) > 0 {
		if err := json.Unmarshal(data, &objects); err != nil {
			return errors.New("canvas snapshot is not valid: " + err.Error())
		}
	}
	return s.replace(objects)
}
