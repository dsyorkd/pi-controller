package services

import (
	"context"
	"fmt"
	"time"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// MaintenanceControl is the upgrade-mode part of the agent lifecycle.
// *AgentLifecycle satisfies it.
type MaintenanceControl interface {
	StartMaintenance(nodeID uint, d time.Duration) (time.Time, error)
	EndMaintenance(nodeID uint) error
}

const (
	// rolloutUpgradeMode is how long each grant of upgrade mode lasts. The keeper
	// renews it well before it ends, so a paused rollout never lets it run out.
	rolloutUpgradeMode = 30 * time.Minute
	// RolloutRenewEvery is how often the keeper renews.
	RolloutRenewEvery = 5 * time.Minute
)

// RolloutMaintenance holds nodes in upgrade mode for rollouts: a worker whose agent
// is silent for ten minutes would otherwise lose K3s. It implements
// rollout.Maintenance, and Renew keeps the grants alive while a rollout waits.
type RolloutMaintenance struct {
	db    *storage.Database
	ctl   MaintenanceControl
	store *RolloutStore
}

// NewRolloutMaintenance creates it.
func NewRolloutMaintenance(db *storage.Database, ctl MaintenanceControl, store *RolloutStore) *RolloutMaintenance {
	return &RolloutMaintenance{db: db, ctl: ctl, store: store}
}

func (m *RolloutMaintenance) nodeID(name string) (uint, error) {
	var n models.Node
	if err := m.db.DB().Select("id").Where("name = ?", name).Take(&n).Error; err != nil {
		return 0, fmt.Errorf("upgrade mode: node %q: %w", name, ErrNotFound)
	}
	return n.ID, nil
}

// Start puts the node in upgrade mode.
func (m *RolloutMaintenance) Start(node string) error {
	id, err := m.nodeID(node)
	if err != nil {
		return err
	}
	_, err = m.ctl.StartMaintenance(id, rolloutUpgradeMode)
	return err
}

// End takes the node out of upgrade mode.
func (m *RolloutMaintenance) End(node string) error {
	id, err := m.nodeID(node)
	if err != nil {
		return err
	}
	return m.ctl.EndMaintenance(id)
}

// Renew extends upgrade mode for every node a rollout still needs in it: the nodes
// of running and paused rollouts that are between their upgrade-mode step and being
// uncordoned, and nodes of any rollout (an aborted one too) whose rollback is
// unfinished. It returns the nodes it renewed and the first failure.
func (m *RolloutMaintenance) Renew(ctx context.Context) ([]string, error) {
	rs, err := m.store.List(false)
	if err != nil {
		return nil, err
	}
	var renewed []string
	var first error
	for _, r := range rs {
		if r.Status == rollout.StatusDone && !r.MinorBack.Holds() {
			continue // a finished update needs nothing, unless its cluster-wide rollback has started and not ended
		}
		for i := range r.Nodes {
			ns := &r.Nodes[i]
			if ctx.Err() != nil {
				return renewed, ctx.Err()
			}
			if !ns.NeedsUpgradeMode() {
				continue
			}
			if r.Status == rollout.StatusAborted && !(ns.RollbackActive || ns.RollbackErr != "" || len(ns.RollbackDone) > 0) {
				continue // an abort released the node; only an unfinished rollback needs it again
			}
			if err := m.Start(ns.Step.Node); err != nil {
				if first == nil {
					first = fmt.Errorf("renewing upgrade mode of %s: %w", ns.Step.Node, err)
				}
				continue
			}
			renewed = append(renewed, ns.Step.Node)
		}
	}
	return renewed, first
}

// Keep renews upgrade mode every interval until ctx ends.
func (m *RolloutMaintenance) Keep(ctx context.Context, every time.Duration, onErr func(error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := m.Renew(ctx); err != nil && onErr != nil {
			onErr(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
