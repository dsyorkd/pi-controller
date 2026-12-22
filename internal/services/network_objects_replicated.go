package services

import (
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// When the fleet shares its state, the whole canvas is replicated as one
// document: a change reads the canvas, edits it in memory and sends the result,
// so every serving node holds the same objects with the same IDs.

// shareCanvas sends objs as the new canvas.
func (s *NetworkObjectService) shareCanvas(objs []models.NetworkObject) error {
	var nodes []models.Node
	if err := s.db.DB().Select("id", "mac_address").Find(&nodes).Error; err != nil {
		return err
	}
	macByID := make(map[uint]string, len(nodes))
	for _, n := range nodes {
		macByID[n.ID] = n.MACAddress
	}
	records := make([]replicated.ObjectRecord, 0, len(objs))
	for _, o := range objs {
		records = append(records, replicated.ObjectRecord{
			ID: o.ID, Kind: o.Kind, Name: o.Name, X: o.X, Y: o.Y, W: o.W, H: o.H, ParentID: o.ParentID,
			Links: replicated.SharedLinks(o.Links, macByID), Config: o.Config, Proposed: o.Proposed,
			CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt,
		})
	}
	return s.repl.Replicate(replicated.Command{Type: replicated.CmdCanvasSet, Canvas: records})
}

func (s *NetworkObjectService) createShared(o *models.NetworkObject) (*models.NetworkObject, error) {
	objs, err := s.List()
	if err != nil {
		return nil, err
	}
	var maxID uint
	for _, x := range objs {
		maxID = max(maxID, x.ID)
	}
	now := time.Now().UTC()
	o.ID, o.CreatedAt, o.UpdatedAt = maxID+1, now, now
	if err := s.shareCanvas(append(objs, *o)); err != nil {
		return nil, fmt.Errorf("create network object: %w", err)
	}
	return o, s.db.DB().First(o, o.ID).Error
}

func (s *NetworkObjectService) updateShared(cur *models.NetworkObject) (*models.NetworkObject, error) {
	objs, err := s.List()
	if err != nil {
		return nil, err
	}
	cur.UpdatedAt = time.Now().UTC()
	for i := range objs {
		if objs[i].ID == cur.ID {
			objs[i] = *cur
		}
	}
	if err := s.shareCanvas(objs); err != nil {
		return nil, fmt.Errorf("update network object: %w", err)
	}
	return cur, s.db.DB().First(cur, cur.ID).Error
}

func (s *NetworkObjectService) deleteShared(id uint) error {
	objs, err := s.List()
	if err != nil {
		return err
	}
	kept := make([]models.NetworkObject, 0, len(objs))
	found := false
	for _, o := range objs {
		switch {
		case o.ID == id:
			found = true
		case o.ParentID != nil && *o.ParentID == id:
			o.ParentID = nil
			kept = append(kept, o)
		default:
			kept = append(kept, o)
		}
	}
	if !found {
		return fmt.Errorf("%w: network object %d", ErrNotFound, id)
	}
	return s.shareCanvas(kept)
}

func (s *NetworkObjectService) commitShared() (int64, error) {
	objs, err := s.List()
	if err != nil {
		return 0, err
	}
	var n int64
	for i := range objs {
		if objs[i].Proposed {
			objs[i].Proposed = false
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, s.shareCanvas(objs)
}

func (s *NetworkObjectService) discardShared() (int64, error) {
	objs, err := s.List()
	if err != nil {
		return 0, err
	}
	kept := make([]models.NetworkObject, 0, len(objs))
	for _, o := range objs {
		if !o.Proposed {
			kept = append(kept, o)
		}
	}
	n := int64(len(objs) - len(kept))
	if n == 0 {
		return 0, nil
	}
	return n, s.shareCanvas(kept)
}
