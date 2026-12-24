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

// resumeEvery is how often the leader looks for installs nobody is watching.
var resumeEvery = 30 * time.Second

// whileLeader calls fn now, and with a gate again every period for as long as
// the gate is open. Doing it again matters: an install started from a follower
// that then restarted has no watcher, and the lead may have changed meanwhile.
// fn must be safe to repeat; the leases make sure two nodes do not do the same
// work.
func whileLeader(ctx context.Context, g LeaderGate, every time.Duration, fn func()) {
	if g == nil {
		fn()
		return
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			if g() {
				fn()
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}
