// Package fleet lets nodes find each other and see who is online, using gossip
// (hashicorp/memberlist). It carries membership and health only, not records:
// replicated records come later and build on this.
package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"
)

// DefaultPort is the gossip port (TCP and UDP).
const DefaultPort = 7946

// Config controls gossip membership.
type Config struct {
	// Name is this node's unique name in the fleet.
	Name string
	// BindAddr and Port are where gossip listens.
	BindAddr string
	Port     int
	// AdvertiseAddr is the address other nodes should use to reach this one.
	// Empty means the memberlist default.
	AdvertiseAddr string
	// SecretKey, when 16, 24 or 32 bytes, encrypts and authenticates gossip.
	SecretKey []byte
	// OtherKeys are older gossip keys still accepted for reading while SecretKey is the one used to send, so a change of
	// secret never splits the membership.
	OtherKeys [][]byte
	// Meta is what this node tells the others about itself.
	Meta Meta
}

// Meta is the small, non-secret description a node gossips about itself. It
// has to fit memberlist's 512-byte limit.
type Meta struct {
	// Serves is true when this node serves the API and UI.
	Serves bool `json:"serves"`
	// APIPort is the port of its API, when it serves one.
	APIPort int    `json:"api_port,omitempty"`
	Version string `json:"version,omitempty"`
	// CmdVersion is the newest replicated-log command format this node understands.
	// The leader writes no format newer than every member has reported.
	CmdVersion int `json:"cmd_version,omitempty"`
	// SealedVersion is the newest format of sealed values in the database this node can read (see sealed.ReadVersion).
	// A change of the key that seals stored secrets starts only when every member has reported at least 2; a member
	// that reports nothing counts as not able.
	SealedVersion int `json:"sealed_version,omitempty"`
}

// Member is one node as seen through gossip.
type Member struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Online  bool   `json:"online"`
	Self    bool   `json:"self"`
	Meta
}

// Fleet is this node's view of the fleet.
type Fleet struct {
	list *memberlist.Memberlist
	// ring holds the gossip keys; nil when gossip has no key.
	ring *memberlist.Keyring
	// authenticated is true when gossip is encrypted with a shared secret.
	authenticated bool
	// stop ends the background retry of Rejoin.
	stop     chan struct{}
	stopOnce sync.Once
}

// SetKeys changes the gossip keys of a running node: primary is the one it sends with, others are still accepted for
// reading. Every key is added before the primary changes and before any is removed, so there is no moment when a key
// that should work does not. A node started without a key has no keyring and refuses.
func (f *Fleet) SetKeys(primary []byte, others ...[]byte) error {
	if f == nil || f.ring == nil {
		return errors.New("fleet: this node's gossip has no key to change")
	}
	want := map[string]bool{string(primary): true}
	for _, k := range append([][]byte{primary}, others...) {
		if err := f.ring.AddKey(k); err != nil {
			return err
		}
		want[string(k)] = true
	}
	if err := f.ring.UseKey(primary); err != nil {
		return err
	}
	for _, k := range f.ring.GetKeys() {
		if !want[string(k)] {
			if err := f.ring.RemoveKey(k); err != nil {
				return err
			}
		}
	}
	return nil
}

// Port is the port gossip listens on, which is the one the system chose when the configuration asked for port 0.
func (f *Fleet) Port() int { return int(f.list.LocalNode().Port) }

// Authenticated reports whether only nodes holding the fleet's secret can take
// part in gossip. Without it anyone on the network can add themselves to the
// member list, so what it says must not be published or trusted.
func (f *Fleet) Authenticated() bool { return f != nil && f.authenticated }

// Start begins gossiping. It does not join anyone yet; call Join.
func Start(cfg Config) (*Fleet, error) {
	if cfg.Name == "" {
		return nil, fmt.Errorf("fleet: a node name is required")
	}
	meta, err := json.Marshal(cfg.Meta)
	if err != nil {
		return nil, err
	}
	if len(meta) > 512 {
		return nil, fmt.Errorf("fleet: node metadata is %d bytes, the limit is 512", len(meta))
	}
	for _, k := range append([][]byte{cfg.SecretKey}, cfg.OtherKeys...) {
		if n := len(k); n != 0 && n != 16 && n != 24 && n != 32 {
			return nil, fmt.Errorf("fleet: the gossip key must be 16, 24 or 32 bytes, not %d", n)
		}
	}

	var ring *memberlist.Keyring
	mc := memberlist.DefaultLANConfig()
	mc.Name = cfg.Name
	mc.BindAddr = cfg.BindAddr
	if mc.BindAddr == "" {
		mc.BindAddr = "0.0.0.0"
	}
	mc.BindPort = cfg.Port
	if cfg.AdvertiseAddr != "" {
		mc.AdvertiseAddr = cfg.AdvertiseAddr
		mc.AdvertisePort = cfg.Port
	}
	if len(cfg.SecretKey) > 0 {
		mc.SecretKey = cfg.SecretKey
		// Always a keyring, so the keys can change while the node runs (see SetKeys).
		var kerr error
		if ring, kerr = memberlist.NewKeyring(cfg.OtherKeys, cfg.SecretKey); kerr != nil {
			return nil, fmt.Errorf("fleet: gossip keys: %w", kerr)
		}
		mc.Keyring = ring
	}
	mc.Delegate = &delegate{meta: meta}
	mc.Logger = log.New(io.Discard, "", 0)

	list, err := memberlist.Create(mc)
	if err != nil {
		return nil, fmt.Errorf("fleet: start gossip: %w", err)
	}
	return &Fleet{list: list, ring: ring, authenticated: len(cfg.SecretKey) > 0, stop: make(chan struct{})}, nil
}

// Join contacts any of the given nodes ("host" or "host:port") and returns how
// many answered. An empty list is not an error: this node simply waits to be
// found.
func (f *Fleet) Join(seeds []string) (int, error) {
	addrs := seedAddresses(seeds)
	if len(addrs) == 0 {
		return 0, nil
	}
	return f.list.Join(addrs)
}

// Rejoin keeps trying the seeds for as long as one of them is not an online member, so that a node that started before
// its seeds (all of them restarting together, say) and two groups that were split by the network and each still have
// members both find each other again. It starts at interval and doubles after each try that leaves a seed missing, up to
// maxRejoinWait, so a seed that was removed for good costs one cheap try every few minutes and writes nothing to the log.
// It does nothing while every seed is a member, and ends with Leave.
func (f *Fleet) Rejoin(seeds []string, interval time.Duration) {
	go func() {
		wait := interval
		for {
			select {
			case <-f.stop:
				return
			case <-time.After(wait):
			}
			if f.seedsMissing(seeds) == 0 {
				wait = interval
				continue
			}
			_, _ = f.Join(seeds) // the error is the same as at start; the next try comes later
			if f.seedsMissing(seeds) == 0 {
				wait = interval
			} else if wait *= 2; wait > maxRejoinWait {
				wait = maxRejoinWait
			}
		}
	}()
}

// maxRejoinWait is the longest pause between two tries of Rejoin.
const maxRejoinWait = 5 * time.Minute

// seedsMissing counts the seeds that are neither this node nor an online member.
func (f *Fleet) seedsMissing(seeds []string) int {
	self := f.list.LocalNode()
	known := map[string]bool{hostPort(self.Addr.String(), int(self.Port)): true}
	for _, m := range f.list.Members() {
		known[hostPort(m.Addr.String(), int(m.Port))] = true
	}
	missing := 0
	for _, addr := range seedAddresses(seeds) {
		if !seedKnown(addr, known) {
			missing++
		}
	}
	return missing
}

func hostPort(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

// seedKnown says whether the seed (host:port, the host a name or an address) is one of the known addresses. A seed that
// cannot be resolved right now counts as not known.
func seedKnown(addr string, known map[string]bool) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return true // not a usable seed: there is nothing to retry
	}
	ips, err := net.LookupHost(host)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if known[net.JoinHostPort(ip, port)] {
			return true
		}
	}
	return false
}

// seedAddresses gives each seed ("host" or "host:port") as host:port, leaving out blanks.
func seedAddresses(seeds []string) []string {
	var addrs []string
	for _, s := range seeds {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, strconv.Itoa(DefaultPort))
		}
		addrs = append(addrs, s)
	}
	return addrs
}

// Members lists every node this one knows about, sorted by name.
func (f *Fleet) Members() []Member {
	self := f.list.LocalNode().Name
	var out []Member
	for _, n := range f.list.Members() {
		m := Member{Name: n.Name, Address: n.Addr.String(), Port: int(n.Port), Online: true, Self: n.Name == self}
		_ = json.Unmarshal(n.Meta, &m.Meta) // a node with unreadable metadata is still a member
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Leave tells the others this node is going away, then stops gossiping.
func (f *Fleet) Leave() error {
	f.stopOnce.Do(func() { close(f.stop) })
	if err := f.list.Leave(0); err != nil {
		return err
	}
	return f.list.Shutdown()
}

// delegate publishes this node's metadata; nothing else is gossiped yet.
type delegate struct{ meta []byte }

func (d *delegate) NodeMeta(limit int) []byte {
	if len(d.meta) > limit {
		return nil
	}
	return d.meta
}

// The rest of memberlist's Delegate interface carries user data between nodes,
// which slice 1 does not use: only the metadata above is gossiped.

func (*delegate) NotifyMsg([]byte) {
	// Nothing is broadcast yet, so there is nothing to receive.
}

func (*delegate) GetBroadcasts(overhead, limit int) [][]byte { return nil }

func (*delegate) LocalState(join bool) []byte { return nil }

func (*delegate) MergeRemoteState(buf []byte, join bool) {
	// No state is exchanged on join yet, so there is nothing to merge.
}
