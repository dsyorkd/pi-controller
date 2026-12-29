package services

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

// RolloutManager starts rollouts and hands out the engine that is running one.
// An engine serializes Run, Skip, Abort and Rollback itself, so every call for one
// rollout must reach the same engine; the manager keeps it while the rollout has
// not ended. A rollout found paused after a restart gets a fresh engine on demand.
type RolloutManager struct {
	store *RolloutStore
	// build makes the engine for one rollout. Its Cluster adapter marks nodes with
	// the rollout's id, so each rollout has its own. It returns an error when the
	// adapters are incomplete (for example no way to read a node's K3s version).
	build func(r *rollout.Rollout) (*rollout.Engine, error)

	// onPoint is told when a node's new restore point is saved; the update service sets it.
	onPoint func(ctx context.Context, rolloutID, node string)

	mu      sync.Mutex
	engines map[string]*rollout.Engine
}

// NewRolloutManager creates the manager.
func NewRolloutManager(store *RolloutStore, build func(r *rollout.Rollout) (*rollout.Engine, error)) *RolloutManager {
	return &RolloutManager{store: store, build: build, engines: map[string]*rollout.Engine{}}
}

// Create saves a rollout for the plan under a new id and claims its nodes. The plan
// must have no open questions; a node that is in another rollout refuses it.
func (m *RolloutManager) Create(cluster string, p updateplan.Plan, settings rollout.Settings) (*rollout.Rollout, error) {
	id, err := NewRolloutID()
	if err != nil {
		return nil, err
	}
	r, err := rollout.New(id, cluster, p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	r.Settings = settings
	// Build the engine first: incomplete adapters refuse before anything is saved.
	e, err := m.build(r)
	if err != nil {
		return nil, err
	}
	e.OnRestorePointSaved = m.onPoint
	if err := m.store.Create(r); err != nil {
		if errors.Is(err, ErrNodeInRollout) {
			return nil, fmt.Errorf("%w: %v", ErrConflict, err)
		}
		return nil, err
	}
	m.mu.Lock()
	m.engines[id] = e
	m.mu.Unlock()
	return r, nil
}

// Engine returns the engine for the rollout: the one already in use, or a new one
// for a rollout that is saved and has not ended.
func (m *RolloutManager) Engine(id string) (*rollout.Engine, error) {
	r, err := m.store.Load(id)
	if err != nil {
		return nil, err
	}
	// An ended rollout can still be rolled back while a changed node holds its restore point.
	if !activeStatus(r.Status) && !r.KeepsRestorePoints() {
		m.mu.Lock()
		delete(m.engines, id)
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: rollout %s is %s", ErrConflict, id, r.Status)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.engines[id]; ok {
		return e, nil
	}
	e, err := m.build(r)
	if err != nil {
		return nil, err
	}
	e.OnRestorePointSaved = m.onPoint
	m.engines[id] = e
	return e, nil
}

// Run goes on with the rollout until it is done, paused or cancelled. Afterwards the
// engine is let go if the rollout has ended.
func (m *RolloutManager) Run(ctx context.Context, id string) error {
	e, err := m.Engine(id)
	if err != nil {
		return err
	}
	defer m.forgetIfEnded(id)
	return e.Run(ctx, id)
}

// Pause asks a running rollout to stop after its current node.
func (m *RolloutManager) Pause(id string) error {
	e, err := m.Engine(id)
	if err != nil {
		return err
	}
	return e.Pause(id)
}

// Abort ends the rollout (cancelling a run in progress).
func (m *RolloutManager) Abort(ctx context.Context, id string) error {
	e, err := m.Engine(id)
	if err != nil {
		return err
	}
	defer m.forgetIfEnded(id)
	return e.Abort(ctx, id)
}

// Skip leaves the paused node as it is and moves on.
func (m *RolloutManager) Skip(ctx context.Context, id string) error {
	e, err := m.Engine(id)
	if err != nil {
		return err
	}
	return e.Skip(ctx, id)
}

// Rollback undoes one node's changes from its restore point.
func (m *RolloutManager) Rollback(ctx context.Context, id, node string, confirmIrreversible bool) error {
	e, err := m.Engine(id)
	if err != nil {
		return err
	}
	return e.Rollback(ctx, id, node, confirmIrreversible)
}

// RolloutActive tells the node page whether a rollout still holds its restore
// points. It reads the saved record, so it also answers for a rollout no engine is
// holding (known is false when it cannot tell, and the page then keeps its pin).
func (m *RolloutManager) RolloutActive(ctx context.Context, id string) (active, known bool) {
	if ctx.Err() != nil {
		return false, false
	}
	r, err := m.store.Load(id)
	if err != nil || r == nil {
		return false, false
	}
	// Aborted but still holding a changed node's restore point counts as active: the
	// node page must not let go of a pin a rollback will need.
	return r.Status == rollout.StatusRunning || r.Status == rollout.StatusPaused || r.KeepsRestorePoints(), true
}

func (m *RolloutManager) forgetIfEnded(id string) {
	r, err := m.store.Load(id)
	if err != nil || activeStatus(r.Status) || r.KeepsRestorePoints() {
		return
	}
	m.mu.Lock()
	delete(m.engines, id)
	m.mu.Unlock()
}
