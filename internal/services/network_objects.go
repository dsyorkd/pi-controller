package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const maxObjectConfigBytes = 8 << 10

// NetworkObjectService stores what users draw on the network canvas.
type NetworkObjectService struct {
	replication
	db      *storage.Database
	network *NetworkService
}

// NewNetworkObjectService creates the service. network may be nil; suggestions
// then work from the saved objects and nodes alone.
func NewNetworkObjectService(db *storage.Database, network *NetworkService) *NetworkObjectService {
	return &NetworkObjectService{db: db, network: network}
}

// List returns every object, saved and proposed.
func (s *NetworkObjectService) List() ([]models.NetworkObject, error) {
	var objs []models.NetworkObject
	if err := s.db.DB().Order("id").Find(&objs).Error; err != nil {
		return nil, fmt.Errorf("list network objects: %w", err)
	}
	return objs, nil
}

func validateObject(o *models.NetworkObject) error {
	o.Name = strings.TrimSpace(o.Name)
	if o.Links == nil {
		o.Links = models.JSONList{}
	}
	if o.Config == nil {
		o.Config = models.JSONMap{}
	}
	if !models.NetworkObjectKinds[o.Kind] {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidInput, o.Kind)
	}
	if o.Name == "" || len(o.Name) > 64 {
		return fmt.Errorf("%w: name must be 1-64 characters", ErrInvalidInput)
	}
	for _, l := range o.Links {
		if !strings.HasPrefix(l, "node:") && !strings.HasPrefix(l, "obj:") {
			return fmt.Errorf("%w: link %q must start with \"node:\" or \"obj:\"", ErrInvalidInput, l)
		}
	}
	if b, err := json.Marshal(o.Config); err != nil || len(b) > maxObjectConfigBytes {
		return fmt.Errorf("%w: config is too large", ErrInvalidInput)
	}
	return nil
}

func (s *NetworkObjectService) checkParent(o *models.NetworkObject) error {
	if o.ParentID == nil {
		return nil
	}
	if *o.ParentID == o.ID && o.ID != 0 {
		return fmt.Errorf("%w: an object can't be its own group", ErrInvalidInput)
	}
	var parent models.NetworkObject
	if err := s.db.DB().First(&parent, *o.ParentID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("%w: group %d not found", ErrInvalidInput, *o.ParentID)
		}
		return err
	}
	if parent.Kind != models.NetObjVLAN && parent.Kind != models.NetObjSubnet && parent.Kind != models.NetObjSDN {
		return fmt.Errorf("%w: only a VLAN, subnet or overlay can hold other objects", ErrInvalidInput)
	}
	return nil
}

// Create adds an object. New objects are proposals until the plan is saved.
func (s *NetworkObjectService) Create(o *models.NetworkObject) (*models.NetworkObject, error) {
	if err := validateObject(o); err != nil {
		return nil, err
	}
	o.ID, o.Proposed = 0, true
	if err := s.checkParent(o); err != nil {
		return nil, err
	}
	if s.repl != nil {
		return s.createShared(o)
	}
	if err := s.db.DB().Create(o).Error; err != nil {
		return nil, fmt.Errorf("create network object: %w", err)
	}
	return o, nil
}

// Update replaces an object's editable fields. Editing a saved object turns it
// back into a proposal so the change is reviewed before it counts.
func (s *NetworkObjectService) Update(id uint, in *models.NetworkObject) (*models.NetworkObject, error) {
	var cur models.NetworkObject
	if err := s.db.DB().First(&cur, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("%w: network object %d", ErrNotFound, id)
		}
		return nil, err
	}
	in.ID, in.Kind = id, cur.Kind
	if err := validateObject(in); err != nil {
		return nil, err
	}
	if err := s.checkParent(in); err != nil {
		return nil, err
	}
	onlyMoved := in.Name == cur.Name && fmt.Sprint(in.Config) == fmt.Sprint(cur.Config) && fmt.Sprint(in.Links) == fmt.Sprint(cur.Links)
	cur.Name, cur.X, cur.Y, cur.W, cur.H = in.Name, in.X, in.Y, in.W, in.H
	cur.ParentID, cur.Links, cur.Config = in.ParentID, in.Links, in.Config
	if !onlyMoved {
		cur.Proposed = true // dragging an object isn't a change worth reviewing
	}
	if s.repl != nil {
		return s.updateShared(&cur)
	}
	if err := s.db.DB().Save(&cur).Error; err != nil {
		return nil, fmt.Errorf("update network object: %w", err)
	}
	return &cur, nil
}

// Delete removes an object and ungroups anything inside it.
func (s *NetworkObjectService) Delete(id uint) error {
	if s.repl != nil {
		return s.deleteShared(id)
	}
	return s.db.DB().Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&models.NetworkObject{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: network object %d", ErrNotFound, id)
		}
		return tx.Model(&models.NetworkObject{}).Where("parent_id = ?", id).Update("parent_id", nil).Error
	})
}

// Commit saves every proposal. In this slice that only records them: nothing is
// changed on any node.
func (s *NetworkObjectService) Commit() (int64, error) {
	if s.repl != nil {
		return s.commitShared()
	}
	res := s.db.DB().Model(&models.NetworkObject{}).Where("proposed = ?", true).Update("proposed", false)
	return res.RowsAffected, res.Error
}

// Discard drops every proposal.
func (s *NetworkObjectService) Discard() (int64, error) {
	if s.repl != nil {
		return s.discardShared()
	}
	res := s.db.DB().Where("proposed = ?", true).Delete(&models.NetworkObject{})
	return res.RowsAffected, res.Error
}

// Suggest builds defaults for a new object from the discovered network, the
// saved objects and the nodes.
func (s *NetworkObjectService) Suggest(ctx context.Context, req SuggestRequest) (*Suggestion, error) {
	objs, err := s.List()
	if err != nil {
		return nil, err
	}
	var nodes []models.Node
	if err := s.db.DB().Find(&nodes).Error; err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	in := SuggestInput{Objects: objs, Nodes: nodes}
	if s.network != nil {
		if m, err := s.network.Map(ctx); err == nil {
			in.Map = m
		}
	}
	return Suggest(in, req)
}
