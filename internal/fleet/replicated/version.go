package replicated

import (
	"encoding/json"
	"fmt"
)

// VersionSource tells a node which command format another member understands, as that member reported it (through
// gossip). ok is false when nothing is known about the member, for example when it has not been heard from.
type VersionSource func(id string) (version int, ok bool)

// ErrVersionNotReady is returned for a command that needs a newer command format than every member is known to
// understand. Try again once the members have been upgraded and have reported it.
type ErrVersionNotReady struct{ Need, Have int }

func (e ErrVersionNotReady) Error() string {
	return fmt.Sprintf("replicated: this change needs command format %d, but not every node in the fleet is known to understand it yet (the fleet can use format %d). Upgrade every node, wait for them to report in, then try again", e.Need, e.Have)
}

// minVersion is the oldest command format any build that can join a fleet writes. Everything below it is refused at
// start-up by the format check, so it is the floor for what a member is assumed to understand.
const minVersion = 1

// SetVersionSource gives the node a way to learn what the other members support. Without one it assumes only
// format 1 for every member, which is always safe.
func (n *Node) SetVersionSource(src VersionSource) { n.versions.Store(&src) }

// supportedBy is the command format member id is known to understand, or minVersion when nothing is known.
func (n *Node) supportedBy(id string) int {
	if p := n.versions.Load(); p != nil && *p != nil {
		if v, ok := (*p)(id); ok && v >= minVersion {
			return v
		}
	}
	return minVersion
}

func (n *Node) newestSupported() int {
	if n.fsm != nil && n.fsm.version > 0 {
		return n.fsm.version
	}
	return CommandVersion
}

// EffectiveVersion is the newest command format the whole fleet is known to understand: this build's own, lowered to
// the oldest of every member of the Raft group (voter or not). A member that has not reported what it supports counts
// as format 1, so a node that is down, or unknown, holds the fleet back instead of being stopped by a newer command.
func (n *Node) EffectiveVersion() int {
	v := n.newestSupported()
	f := n.r.GetConfiguration()
	if f.Error() != nil {
		return minVersion
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == n.id {
			continue // this node itself: newestSupported already covers it
		}
		if m := n.supportedBy(string(s.ID)); m < v {
			v = m
		}
	}
	return v
}

// highWater is the newest command format already written to this fleet's log or snapshot, as far as this node has applied.
func (n *Node) highWater() int {
	if n.fsm == nil {
		return minVersion
	}
	if v := int(n.fsm.maxSeen.Load()); v > minVersion {
		return v
	}
	return minVersion
}

// checkCanJoin refuses a node that does not understand a command format the fleet has already written: it would stop
// applying the log the moment it replayed it. A node that has not reported what it supports cannot be vouched for
// either, once the fleet has gone past format 1.
func (n *Node) checkCanJoin(id string) error {
	hw := n.highWater()
	if hw <= minVersion {
		return nil
	}
	if have := n.supportedBy(id); have < hw {
		return fmt.Errorf("replicated: node %s reports command format %d (or has not reported one), but this fleet already uses format %d, so it could not read the fleet's log. Upgrade it, wait until it shows in the fleet, then admit it again", id, have, hw)
	}
	return nil
}

// seen records the command format of something applied, so the high-water mark follows the log and snapshots.
func (f *fsm) seen(v int) {
	for {
		cur := f.maxSeen.Load()
		if int32(v) <= cur || f.maxSeen.CompareAndSwap(cur, int32(v)) {
			return
		}
	}
}

// stampSnapshot sets the format version of a snapshot to the newest format actually written to the fleet, not the
// newest this build could write, so a node that only understands what was written can still restore it.
func stampSnapshot(data []byte, v int) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return data
	}
	if _, ok := m[snapshotVersionKey]; !ok {
		return data
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return data
	}
	m[snapshotVersionKey] = raw
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}
