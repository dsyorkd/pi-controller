package replicated

import "time"

// noLeaderGrace is how long a node that cannot see a leader is held back after
// it starts. Past it the node answers anyway (see CaughtUp).
var noLeaderGrace = 30 * time.Second

// CaughtUp reports whether this node's accounts and settings are as current as
// the group's committed log, so that a session check or a login on it can be
// trusted. Use it to hold back sign-in and session checks (answer 503) while it
// is false, so that a revoked session is not accepted by a node that has not yet
// replayed the revocation, for example just after a restart or a snapshot install.
//
//   - A node with no replication (a nil *Node) is always caught up.
//   - Leader or follower: true once everything the group has committed has been
//     applied to this node's database.
//   - A one-node group elects itself within a second or two of starting, so it
//     is caught up as soon as it has replayed its own log. `pi fleet recover`
//     rebuilds exactly such a group, so the user is never locked out of it.
//   - No leader known (the other nodes are down or out of reach): the node is
//     held back for noLeaderGrace after it starts, which covers an election in
//     progress. After that it answers with what it has. Refusing every login on
//     the one machine the user can reach would be worse than the risk of a
//     revocation made elsewhere not having arrived, which any partition has.
func (n *Node) CaughtUp() bool {
	if n == nil {
		return true
	}
	return caughtUp(n.r.Leader() != "", n.r.CommitIndex(), n.r.AppliedIndex(), time.Since(n.started))
}

// caughtUp is the decision CaughtUp makes, apart from reading the node.
func caughtUp(haveLeader bool, commit, applied uint64, sinceStart time.Duration) bool {
	if !haveLeader {
		return sinceStart >= noLeaderGrace
	}
	return applied >= commit
}
