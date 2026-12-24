package services

import (
	"context"
	"time"
)

// LeaderGate says whether this node may run work that must happen on one node
// of the fleet only: resuming an install, removing a silent node, polling a
// cluster. A nil gate always says yes, which is the single-node case. With
// replication on, the gate is true only on the Raft leader, so two serving
// nodes do not both start the same K3s install or remove the same node.
type LeaderGate func() bool

// Open reports whether the work may run here now.
func (g LeaderGate) Open() bool { return g == nil || g() }

// gateWatchEvery is how often a node checks whether it became the leader.
const gateWatchEvery = 2 * time.Second

// onLeadership calls fn every time the gate goes from closed to open, and once
// at the start if it is open. Losing the gate stops nothing that already runs:
// its writes are refused by the fleet once this node is no longer the leader.
func onLeadership(ctx context.Context, g LeaderGate, every time.Duration, fn func()) {
	if g == nil {
		fn()
		return
	}
	go func() {
		was := false
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			if now := g(); now && !was {
				fn()
				was = now
			} else {
				was = now
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}
