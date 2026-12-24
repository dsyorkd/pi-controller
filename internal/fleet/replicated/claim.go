package replicated

import (
	"errors"
	"sync"
	"time"
)

// settingReader is a store that can say what a shared setting holds.
type settingReader interface {
	Setting(key string) (string, bool, error)
}

// Setting reads one shared setting from the node's database.
func (m MultiStore) Setting(key string) (string, bool, error) {
	return SettingsStore{DB: m.db}.Setting(key)
}

// claimBook remembers, for each claim, when THIS node first saw its current
// value, on the node's monotonic clock. Every node keeps one, since every node
// applies the log; only the leader's is used to judge a lease.
type claimBook struct {
	mu   sync.Mutex
	seen map[string]claimSeen
}

type claimSeen struct {
	value string
	at    time.Time // carries a monotonic reading
}

func (b *claimBook) observe(key, value string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen == nil {
		b.seen = map[string]claimSeen{}
	}
	if cur, ok := b.seen[key]; !ok || cur.value != value {
		b.seen[key] = claimSeen{value: value, at: time.Now()}
	}
}

// unchangedFor says how long this node has seen the value unchanged. A value it
// never saw counts from now, so a new leader waits a full lease before it
// believes one has run out.
func (b *claimBook) unchangedFor(key, value string) time.Duration {
	b.observe(key, value)
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Since(b.seen[key].at)
}

// prepareClaim runs on the leader before a claim is proposed. It decides, with
// this node's own monotonic clock and never the caller's, whether the claim may
// replace what is stored, and records the stored value in cmd.Expect so that
// applying it is a plain compare-and-set.
func (n *Node) prepareClaim(cmd *Command) error {
	owner, _, ok := parseClaim(cmd.Value)
	if cmd.Key == "" || !ok || owner == "" {
		return errors.New("replicated: a claim needs a key and a value of the form owner|ttl|nonce")
	}
	rd, ok := n.fsm.store.(settingReader)
	if !ok {
		return errors.New("replicated: this store cannot hold claims")
	}
	cur, exists, err := rd.Setting(cmd.Key)
	if err != nil {
		return err
	}
	if !exists {
		cmd.Expect = nil
		return nil
	}
	holder, ttl, parsed := parseClaim(cur)
	switch {
	case !parsed, holder == owner, ttl == 0:
		// unreadable, the same owner renewing, or a lease its holder gave up
	case n.fsm.claims.unchangedFor(cmd.Key, cur) < ttl:
		return ErrClaimed
	}
	cmd.Expect = &cur
	return nil
}
