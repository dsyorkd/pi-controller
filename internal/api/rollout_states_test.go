package api

import (
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// The rollout engine answers the restore point page's question of whether a rollout is still active, so the server can
// be given the engine with WithRolloutStates where it creates one.
var _ services.RolloutStates = (*rollout.Engine)(nil)
