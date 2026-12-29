package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// ErrNodeInRollout means a node is already part of a rollout that has not ended.
var ErrNodeInRollout = errors.New("a node is already in an update that has not ended")

// RolloutStore keeps rollouts in the database. It implements rollout.Store, makes
// ids that are never reused, and lets a node be in only one rollout that has not
// ended: the database enforces it with a unique index, so two requests at the same
// moment cannot both win.
type RolloutStore struct{ db *storage.Database }

// NewRolloutStore creates the store.
func NewRolloutStore(db *storage.Database) *RolloutStore { return &RolloutStore{db: db} }

type rolloutRow struct {
	ID        string `gorm:"primaryKey"`
	Cluster   string
	Status    string
	Body      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (rolloutRow) TableName() string { return "rollouts" }

type rolloutNodeRow struct {
	RolloutID string `gorm:"primaryKey"`
	Node      string `gorm:"primaryKey"`
	Active    bool
}

func (rolloutNodeRow) TableName() string { return "rollout_nodes" }

// active says whether the rollout still holds its nodes: ready, running or paused.
func activeStatus(s rollout.Status) bool {
	return s == rollout.StatusReady || s == rollout.StatusRunning || s == rollout.StatusPaused
}

// NewRolloutID makes an unguessable id that is safe as a node-side restore id
// (letters and digits, short).
func NewRolloutID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ro-" + hex.EncodeToString(b), nil
}

// Create saves a new rollout and claims its nodes. It fails with ErrNodeInRollout,
// naming the nodes, when any of them is in a rollout that has not ended; nothing is
// saved then.
func (s *RolloutStore) Create(r *rollout.Rollout) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rolloutRow{ID: r.ID, Cluster: r.Cluster, Status: string(r.Status), Body: string(body)}).Error; err != nil {
			return fmt.Errorf("saving rollout %s: %w", r.ID, err)
		}
		var busy []string
		for _, ns := range r.Nodes {
			var n int64
			if err := tx.Model(&rolloutNodeRow{}).Where("node = ? AND active = ?", ns.Step.Node, true).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				busy = append(busy, ns.Step.Node)
				continue
			}
			if err := tx.Create(&rolloutNodeRow{RolloutID: r.ID, Node: ns.Step.Node, Active: true}).Error; err != nil {
				// a concurrent Create got there between the count and the insert
				busy = append(busy, ns.Step.Node)
			}
		}
		if len(busy) > 0 {
			return fmt.Errorf("%w: %s", ErrNodeInRollout, strings.Join(busy, ", "))
		}
		return nil
	})
}

// Save stores the rollout's progress and, once it has ended, lets its nodes go.
func (s *RolloutStore) Save(r *rollout.Rollout) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.DB().Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&rolloutRow{}).Where("id = ?", r.ID).
			Updates(map[string]any{"status": string(r.Status), "body": string(body), "updated_at": time.Now()})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: %s", rollout.ErrNotFound, r.ID)
		}
		return syncClaims(tx, r)
	})
}

// syncClaims makes the node locks follow the rollout: all of them while it has not
// ended, none once it is done, and after an abort only those of nodes that were
// changed and not rolled back (their restore point is still needed). A node that
// is rolled back, or released by a person, is free to be updated again.
func syncClaims(tx *gorm.DB, r *rollout.Rollout) error {
	if activeStatus(r.Status) {
		return nil
	}
	if err := tx.Model(&rolloutNodeRow{}).Where("rollout_id = ?", r.ID).Update("active", false).Error; err != nil {
		return err
	}
	if r.Status == rollout.StatusAborted {
		for i := range r.Nodes {
			if r.Nodes[i].HoldsRestorePoint() {
				if err := claimNode(tx, r.ID, r.Nodes[i].Step.Node); err != nil {
					return err
				}
			}
		}
	}
	// A cluster rollback that has started and not ended holds every node it covers, failed or not, so no update can
	// start on them (and the rollback cannot start while an update holds one).
	if r.MinorBack.Holds() {
		for _, n := range r.MinorBack.Nodes() {
			if err := claimNode(tx, r.ID, n); err != nil {
				return err
			}
		}
	}
	return nil
}

// claimNode makes the rollout hold the node again; ErrNodeInRollout when another rollout holds it.
func claimNode(tx *gorm.DB, id, node string) error {
	var other int64
	if err := tx.Model(&rolloutNodeRow{}).Where("node = ? AND active = ? AND rollout_id <> ?", node, true, id).Count(&other).Error; err != nil {
		return err
	}
	if other > 0 {
		return fmt.Errorf("%w: %s", ErrNodeInRollout, node)
	}
	return tx.Model(&rolloutNodeRow{}).Where("rollout_id = ? AND node = ?", id, node).Update("active", true).Error
}

// ReleaseNode records that a person let go of one node of an ended rollout without
// rolling it back, and frees the node for a new rollout. It refuses a rollout that has
// not ended, a node that is not in it, and one that holds nothing. Letting go of the
// restore point on the node itself is the caller's step, and comes first.
func (s *RolloutStore) ReleaseNode(id, node string) error {
	r, err := s.Load(id)
	if err != nil {
		return err
	}
	if activeStatus(r.Status) {
		return fmt.Errorf("%w: rollout %s has not ended", ErrConflict, id)
	}
	for i := range r.Nodes {
		if r.Nodes[i].Step.Node != node {
			continue
		}
		if !r.Nodes[i].HoldsRestorePoint() {
			return fmt.Errorf("%w: rollout %s holds nothing of %s", ErrConflict, id, node)
		}
		r.Nodes[i].Released = true
		return s.Save(r)
	}
	return fmt.Errorf("%w: node %s is not in rollout %s", ErrNotFound, node, id)
}

// Load reads one rollout; an unknown id gives rollout.ErrNotFound.
func (s *RolloutStore) Load(id string) (*rollout.Rollout, error) {
	var row rolloutRow
	err := s.db.DB().Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w: %s", rollout.ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var r rollout.Rollout
	if err := json.Unmarshal([]byte(row.Body), &r); err != nil {
		return nil, fmt.Errorf("reading rollout %s: %w", id, err)
	}
	return &r, nil
}

// List returns the rollouts newest first (all, or only those that have not ended).
func (s *RolloutStore) List(onlyActive bool) ([]*rollout.Rollout, error) {
	var rows []rolloutRow
	q := s.db.DB().Order("created_at DESC, id DESC")
	if onlyActive {
		q = q.Where("status IN ?", []string{string(rollout.StatusReady), string(rollout.StatusRunning), string(rollout.StatusPaused)})
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*rollout.Rollout, 0, len(rows))
	for _, row := range rows {
		var r rollout.Rollout
		if err := json.Unmarshal([]byte(row.Body), &r); err != nil {
			return nil, fmt.Errorf("reading rollout %s: %w", row.ID, err)
		}
		out = append(out, &r)
	}
	return out, nil
}

// Recover runs once at start-up. A rollout saved as running was cut off by the
// restart (also when the controller was updating its own machine): it comes back
// paused, naming the step that was in flight, with its restore points, pins and
// upgrade mode untouched, and never carries on by itself. A person decides to run
// it again, skip, roll back or abort. It returns the ids it paused.
func (s *RolloutStore) Recover(ctx context.Context) ([]string, error) {
	rs, err := s.List(true)
	if err != nil {
		return nil, err
	}
	var paused []string
	for _, r := range rs {
		if r.Status != rollout.StatusRunning {
			continue
		}
		r.Status = rollout.StatusPaused
		r.Message = "interrupted by a restart of the controller"
		if r.Cursor < len(r.Nodes) {
			ns := &r.Nodes[r.Cursor]
			if ns.InFlight != "" {
				r.Message = fmt.Sprintf("%s: interrupted during %s by a restart of the controller; run again to repeat that step", ns.Step.Node, ns.InFlight)
			}
			ns.Err = r.Message
		}
		if err := s.Save(r); err != nil {
			return paused, err
		}
		paused = append(paused, r.ID)
	}
	return paused, ctx.Err()
}
