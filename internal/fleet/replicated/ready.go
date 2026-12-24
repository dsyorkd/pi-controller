package replicated

import (
	"strconv"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// noLeaderGrace is how long a node that cannot see a leader is held back after
// it starts. Past it the node answers anyway (see CaughtUp).
var noLeaderGrace = 30 * time.Second

// readyEvery is how often the node re-checks that it is current, and readyStale
// is how old a check may be before CaughtUp stops trusting it.
var (
	readyEvery = 500 * time.Millisecond
	readyStale = 5 * time.Second
)

// maxUnappliedScan bounds how many log entries a follower looks through when
// working out whether the ones it has not finished applying matter.
const maxUnappliedScan = 2000

type readiness struct {
	ok atomic.Bool
	at atomic.Int64 // unix nanoseconds of the last check
	// barrierTerm is the leader term in which this node last got a Barrier through.
	barrierTerm string
}

// CaughtUp reports whether this node's accounts and settings include everything
// the group has committed, so that a login or a session check on it can be
// trusted. Use it to hold back sign-in and session checks (answer 503) while it
// is false: otherwise a node that has not yet replayed a revocation, for example
// just after a restart or a snapshot install, would still accept the session.
//
// It is the result of a check made twice a second, not a fresh one per call. A
// revocation made in the last half second can therefore still be missed, which
// is no different from any replication lag.
//
//   - A node with no replication (a nil *Node) is always caught up.
//   - The leader is caught up once it has got a Barrier through in its current
//     term: everything committed before it became leader has then been applied.
//   - A follower asks the leader (over the forwarding connection) how far the
//     group has committed, and is caught up once it has applied that far. Its own
//     commit index cannot say this: after a restart it is unknown until the
//     leader is heard from, and it never goes past the node's own last log
//     entry, so a node that is far behind cannot see how far. A follower that
//     cannot ask (no forwarding, the leader unreachable) is not caught up.
//   - A node starts out not caught up, and stays so until a check has passed.
//   - No leader known (the other nodes are down or out of reach): held back for
//     noLeaderGrace after the node starts, which covers an election in progress,
//     then it answers with what it has. A one-node group elects itself within a
//     second or two, and `pi fleet recover` rebuilds exactly such a group, so the
//     user is never locked out of it. Refusing every login on the one machine the
//     user can reach would be worse than a revocation made elsewhere not having
//     arrived, which any partition has.
func (n *Node) CaughtUp() bool {
	if n == nil {
		return true
	}
	if (n.fsm != nil && n.fsm.haltErr.Load() != nil) || !n.ready.ok.Load() {
		return false
	}
	return time.Since(time.Unix(0, n.ready.at.Load())) <= readyStale
}

// watchReady keeps CaughtUp current until the node is closed.
func (n *Node) watchReady() {
	t := time.NewTicker(readyEvery)
	defer t.Stop()
	for {
		n.ready.ok.Store(n.checkReady())
		n.ready.at.Store(time.Now().UnixNano())
		select {
		case <-n.stopReady:
			return
		case <-t.C:
		}
	}
}

// checkReady makes one check of whether this node is current.
func (n *Node) checkReady() bool {
	if n.r.State() == raft.Leader {
		term := n.r.Stats()["term"]
		if n.ready.barrierTerm == term {
			return true
		}
		if err := n.r.Barrier(5 * time.Second).Error(); err != nil {
			return false
		}
		n.ready.barrierTerm = term
		return true
	}
	leader := string(n.r.Leader())
	if leader == "" {
		return time.Since(n.started) >= noLeaderGrace
	}
	if n.forward.Load() == nil {
		return false
	}
	reply, err := n.exchange(leader, forwardRequest{Status: true}, 3*time.Second)
	if err != nil || reply.Code != "" || reply.Commit == 0 {
		return false
	}
	return n.hasApplied(reply.Commit)
}

// hasApplied reports whether everything up to the log position target is in this
// node's store. Raft's applied index only says an entry was handed to the state
// machine, so the entries between what the state machine has finished and target
// are checked: if none of them is a command, nothing is missing.
func (n *Node) hasApplied(target uint64) bool {
	if n.r.AppliedIndex() < target {
		return false
	}
	done := n.fsm.applied.Load()
	if snap, err := strconv.ParseUint(n.r.Stats()["last_snapshot_index"], 10, 64); err == nil && snap > done {
		done = snap // a restored snapshot already holds everything up to it
	}
	for idx := done + 1; idx <= target; idx++ {
		if idx-done > maxUnappliedScan {
			return false
		}
		var l raft.Log
		if err := n.logs.GetLog(idx, &l); err != nil || l.Type == raft.LogCommand {
			return false
		}
	}
	return true
}
