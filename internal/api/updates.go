package api

import (
	"context"

	"github.com/dsyorkd/pi-controller/internal/services"
)

// WithRolloutAgent lets the controller start and steer cluster updates: the agent
// client the rollout drives, and how it reaches Kubernetes (nil uses the real one).
// It needs WithUpdateAgent too, for the plans the rollouts are built from.
func WithRolloutAgent(agent services.RolloutAgent, kube services.KubeOpsFactory) Option {
	return func(s *Server) { s.rolloutAgent, s.rolloutKube = agent, kube }
}

// setupUpdates builds the update service once the agent lifecycle exists (upgrade
// mode is its). At start-up every rollout that was running comes back paused, and a
// keeper renews upgrade mode for the nodes the rollouts still need.
func (s *Server) setupUpdates() {
	if s.updatePlanner == nil || s.rolloutAgent == nil || s.agentLifecycle == nil {
		return
	}
	store := services.NewRolloutStore(s.database)
	maint := services.NewRolloutMaintenance(s.database, s.agentLifecycle, store)
	build := services.NewRolloutEngineBuilder(services.RolloutEngineDeps{
		DB: s.database, Agent: s.rolloutAgent, Kube: s.rolloutKube, Maint: maint, Store: store,
	})
	mgr := services.NewRolloutManager(store, build)
	s.updates = services.NewUpdateService(s.database, s.updatePlanner, mgr, store, s.rolloutAgent, maint, s.logger)
	s.updates.EnableClusterRollback(s.rolloutAgent, s.rolloutKube, 0)

	ctx, cancel := context.WithCancel(context.Background())
	s.stopUpdates = cancel
	if ids, err := store.Recover(ctx); err != nil {
		s.logger.WithError(err).Error("Could not pause the updates that were running")
	} else if len(ids) > 0 {
		s.logger.WithField("rollouts", ids).Warn("Updates that were running when the controller stopped are paused; nothing continues by itself")
	}
	go maint.Keep(ctx, services.RolloutRenewEvery, func(err error) {
		s.logger.WithError(err).Warn("Could not renew upgrade mode for an update")
	})
	if s.nodeSystem != nil && s.rolloutStates == nil {
		s.nodeSystem.SetRolloutStates(mgr)
	}
}
