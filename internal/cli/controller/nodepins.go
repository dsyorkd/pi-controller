package controller

import (
	"github.com/dsyorkd/pi-controller/internal/api/handlers"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// nodePins shows and requires the pinned keys of the fleet's members.
type nodePins struct {
	db   *storage.Database
	repl services.Replicator
	node *replicated.Node
}

func (p nodePins) Status() (handlers.PinStatus, error) {
	members, err := p.node.MemberIDs()
	if err != nil {
		return handlers.PinStatus{}, err
	}
	pinned, missing, required, err := services.PinStatus(p.db.DB(), members)
	return handlers.PinStatus{Pinned: pinned, Missing: missing, Required: required}, err
}

func (p nodePins) Require() error {
	if !p.node.IsLeader() {
		return replicated.ErrNotLeader{Leader: p.node.Leader()}
	}
	members, err := p.node.MemberIDs()
	if err != nil {
		return err
	}
	return services.RequirePins(p.db.DB(), p.repl, members)
}
