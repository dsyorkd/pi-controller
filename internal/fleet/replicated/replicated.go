// Package replicated keeps the fleet's shared records identical on every
// serving node using a Raft log (hashicorp/raft). A change is a small typed
// command; once a majority has logged it, every node applies it to its own
// store. Reads stay local.
package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	boltdb "github.com/hashicorp/raft-boltdb/v2"
)

// SQL conditions used by several stores.
const (
	whereMAC  = "mac_address = ?"
	whereName = "name = ?"
)

// Command types.
const (
	CmdSetSetting    = "setting.set"
	CmdDeleteSetting = "setting.delete"
	// CmdConsumeSetting deletes a setting and fails if it was already gone, so of
	// several callers racing to use something up exactly one succeeds.
	CmdConsumeSetting = "setting.consume"
	// CmdClaimSetting takes a lease on a key. Value is "owner|ttl|nonce" (see
	// ClaimValue). No clock is involved: the leader decides whether the current
	// holder's lease ran out by how long ITS OWN monotonic clock has seen the
	// stored value unchanged, and puts what it saw in Expect. Applying the command
	// is then a plain compare-and-set on that value, the same on every node. A
	// node with a wrong clock can neither steal a live lease nor lose its own.
	CmdClaimSetting = "setting.claim"
	CmdNodeUpsert   = "node.upsert"
	CmdNodeDelete   = "node.delete"

	CmdNodeAssign    = "node.assign"
	CmdClusterUpsert = "cluster.upsert"
	CmdClusterDelete = "cluster.delete"

	CmdTokenCreate = "token.create"
	CmdTokenUse    = "token.use"

	CmdRequestCreate  = "request.create"
	CmdRequestApprove = "request.approve"
	CmdRequestDeny    = "request.deny"
	CmdRequestDeliver = "request.deliver"
	CmdRequestPurge   = "request.purge"

	CmdUserUpsert = "user.upsert"
	CmdUserDelete = "user.delete"

	CmdCanvasSet = "canvas.set"

	// CmdImport carries a whole snapshot of the shared records, in Value. The
	// first node of a fleet sends it so the data it already holds reaches every
	// node that joins.
	CmdImport = "import.restore"
)

// CommandVersion is the newest command format this build understands. A
// command carries the version of the node that proposed it. A node that finds a
// command with a newer version stops applying the log (see fsm.Apply) rather
// than apply part of it: it would otherwise skip fields it does not know, such
// as a join that also stores the node.
//
// Never raise CommandVersion until the leader waits for every member to report
// that it supports the new version before it proposes a command stamped with it.
// Otherwise the first upgraded leader stops every older node at once. That check
// is audit item F-027 and must land before the version is ever raised.
const CommandVersion = 1

// snapshotVersionKey holds CommandVersion in a snapshot. A snapshot without it
// counts as version 0.
const snapshotVersionKey = "_version"

// Command is one change to a shared record.
type Command struct {
	// keepExpect (never sent or stored) tells the leader that the caller has set Expect itself and it must not be
	// replaced with the leader's own view. See ClaimExpecting.
	keepExpect bool
	// V is the command format version, set when the command is proposed.
	V int `json:"v,omitempty"`
	// Need is the command format a change cannot be written without. It travels with a forwarded write so the leader can
	// check it, but is not stored in the log (V is). A proposal whose Need is newer than the fleet understands is
	// refused with ErrVersionNotReady.
	Need  int    `json:"need,omitempty"`
	Type  string `json:"type"`
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
	// Node is the payload of node.upsert. node.delete names the node by its
	// MAC address in Key.
	Node       *NodeIdentity  `json:"node,omitempty"`
	Membership *Membership    `json:"membership,omitempty"`
	Cluster    *ClusterRecord `json:"cluster,omitempty"`
	Token      *TokenRecord   `json:"token,omitempty"`
	Request    *RequestRecord `json:"request,omitempty"`
	User       *UserRecord    `json:"user,omitempty"`
	// Canvas is the payload of canvas.set: every object on the network canvas.
	Canvas []ObjectRecord `json:"canvas,omitempty"`
	// Now is the time the proposer decided on. Expiry checks use it, never the
	// local clock, so every node reaches the same answer from the same log.
	Now time.Time `json:"now,omitempty"`
	// Expect is the value a claim replaces: nil for "no claim exists". Set by the
	// leader, never by the caller.
	Expect *string `json:"expect,omitempty"`
}

// Store is where a node keeps the shared records. Apply must be deterministic:
// the same commands in the same order give the same records on every node.
type Store interface {
	Apply(cmd Command) error
	// Snapshot returns all shared records, and Restore replaces them.
	Snapshot() ([]byte, error)
	Restore(data []byte) error
}

// ErrOutcomeUnknown is returned when leadership was lost while a command was
// being committed: it may or may not have been applied. It is never retried or
// forwarded to the new leader, because the first copy may have committed and
// applying it again (a token used twice, a record changed twice) would be wrong.
// The caller reads the records back before trying again.
var ErrOutcomeUnknown = errors.New("the fleet could not confirm whether the change was made because the leader changed; check the current state before trying again")

// ErrNotLeader is returned by Apply on a node that is not the leader. Leader is
// the leader's Raft address, empty when there is none (no majority).
type ErrNotLeader struct{ Leader string }

func (e ErrNotLeader) Error() string {
	if e.Leader == "" {
		return "fleet has no majority: no leader is elected"
	}
	return "this node is not the leader; the leader is " + e.Leader
}

// Config describes one node's place in the group.
type Config struct {
	// ID is the node's unique name. Addr is where it listens for Raft traffic.
	ID   string
	Addr string
	// DataDir holds the Raft log and snapshots.
	DataDir string
	Store   Store
	// Bootstrap starts a new one-voter group. Only the first node of a fleet
	// does this; every other node is added by the leader.
	Bootstrap bool
	// Fast shortens election timeouts, for tests.
	Fast bool
	// Warn, when set, receives what Raft itself reports at warning level or above
	// (failed handshakes, lost leaders, certificates that are refused), which is
	// otherwise discarded and leaves a node that cannot connect without a reason.
	Warn func(msg string)
	// LeaseForTests, for tests, is how long a leader keeps leading without hearing from a majority, with the election
	// and heartbeat timeouts raised to match. A test that needs a write to be in flight when the majority is lost
	// uses a long one, so the write is sent before the leader gives up. Zero leaves Fast's or Raft's own timeouts.
	LeaseForTests time.Duration
	// CompactEvery, for tests, makes Raft take a snapshot (and drop old log
	// entries) every this many entries, so a node that was away has to install
	// one. Zero leaves Raft's defaults.
	CompactEvery int
	// TLS encrypts and authenticates all Raft traffic. It is required: without
	// it anyone on the network could join the group and write to every node.
	TLS *TLS
	// PlaintextForTests allows a nil TLS, so tests need no certificates. Nothing
	// outside tests may set it.
	PlaintextForTests bool
	// Listener, for tests, is a listener already bound to Addr, which the node serves Raft traffic on instead of
	// binding Addr itself. A test that holds the port open from the moment it picks it until the node starts never
	// loses it to another process on the machine. The node closes it with the rest of its transport.
	Listener net.Listener
}

// Node is a member of the replicated group.
type Node struct {
	// forward is set by ServeForward, and lets this node pass writes to the leader.
	forward atomic.Pointer[forwarder]
	fsm     *fsm
	// id is this node's own name in the Raft group.
	id string
	// versions tells what command format each member understands (see SetVersionSource).
	versions atomic.Pointer[VersionSource]

	signMu    sync.Mutex
	signer    CertSigner
	guard     ForwardGuard
	opHandler OpHandler
	limits    requestLimits
	// created is true when Start formed a brand new group.
	created bool
	started time.Time
	// ready is kept up to date by watchReady and read by CaughtUp.
	ready     readiness
	stopReady chan struct{}
	closeOnce sync.Once
	r         *raft.Raft
	transport *raft.NetworkTransport
	logs      *boltdb.BoltStore
}

// Start opens the Raft state in cfg.DataDir and begins serving.
func Start(cfg Config) (*Node, error) {
	if cfg.ID == "" || cfg.Addr == "" || cfg.DataDir == "" || cfg.Store == nil {
		return nil, errors.New("replicated: ID, Addr, DataDir and Store are required")
	}
	if cfg.TLS == nil && !cfg.PlaintextForTests {
		return nil, errors.New("replicated: TLS is required, because Raft traffic without it is open to anyone on the network")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	rc := raft.DefaultConfig()
	rc.LocalID = raft.ServerID(cfg.ID)
	rc.LogOutput = io.Discard
	if cfg.Warn != nil {
		rc.Logger = warnLogger(cfg.Warn)
	}
	if cfg.Fast {
		// Short enough that tests are quick, long enough that a busy CI runner running the race detector does
		// not starve a leader of its heartbeats and make it step down mid-test.
		rc.HeartbeatTimeout = 250 * time.Millisecond
		rc.ElectionTimeout = 250 * time.Millisecond
		rc.LeaderLeaseTimeout = 125 * time.Millisecond
		rc.CommitTimeout = 10 * time.Millisecond
		// Small batches, so a node that is far behind catches up in several steps.
		rc.MaxAppendEntries = 8
	}

	if cfg.LeaseForTests > 0 {
		rc.HeartbeatTimeout = cfg.LeaseForTests
		rc.ElectionTimeout = cfg.LeaseForTests
		rc.LeaderLeaseTimeout = cfg.LeaseForTests
	}

	if cfg.CompactEvery > 0 {
		rc.SnapshotThreshold = uint64(cfg.CompactEvery)
		rc.TrailingLogs = 5
		rc.SnapshotInterval = 50 * time.Millisecond
	}

	advertise, err := net.ResolveTCPAddr("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("replicated: resolve %s: %w", cfg.Addr, err)
	}
	transport, err := newTransport(cfg, advertise)
	if err != nil {
		return nil, fmt.Errorf("replicated: transport: %w", err)
	}
	logs, err := boltdb.NewBoltStore(filepath.Join(cfg.DataDir, "raft.db"))
	if err != nil {
		_ = transport.Close()
		return nil, fmt.Errorf("replicated: log store: %w", err)
	}
	snaps, err := raft.NewFileSnapshotStore(cfg.DataDir, 2, io.Discard)
	if err != nil {
		_ = logs.Close()
		_ = transport.Close()
		return nil, fmt.Errorf("replicated: snapshot store: %w", err)
	}
	machine := &fsm{store: cfg.Store}
	r, err := raft.NewRaft(rc, machine, logs, logs, snaps, transport)
	if err != nil {
		_ = logs.Close()
		_ = transport.Close()
		return nil, fmt.Errorf("replicated: start raft: %w", err)
	}
	n := &Node{id: cfg.ID, r: r, transport: transport, logs: logs, fsm: machine, started: time.Now(), stopReady: make(chan struct{})}
	if cfg.TLS != nil {
		cfg.TLS.bind(n)
	}

	if cfg.Bootstrap {
		has, err := raft.HasExistingState(logs, logs, snaps)
		if err != nil {
			_ = n.Close()
			return nil, err
		}
		if !has {
			f := r.BootstrapCluster(raft.Configuration{Servers: []raft.Server{{ID: rc.LocalID, Address: transport.LocalAddr()}}})
			if err := f.Error(); err != nil {
				_ = n.Close()
				return nil, fmt.Errorf("replicated: bootstrap: %w", err)
			}
			n.created = true
		}
	}
	go n.watchReady()
	return n, nil
}

// Apply replicates a command and waits until it is applied on this node. It
// returns ErrNotLeader on a follower.
func (n *Node) Apply(cmd Command, timeout time.Duration) error {
	_, err := n.applyIndex(cmd, timeout)
	return err
}

// applyIndex applies cmd and also returns its position in the log, so a caller
// on another node can wait until it has applied that position too.
func (n *Node) applyIndex(cmd Command, timeout time.Duration) (uint64, error) {
	if n.r.State() != raft.Leader {
		return 0, ErrNotLeader{Leader: string(n.r.Leader())}
	}
	if cmd.Type == CmdClaimSetting && !cmd.keepExpect {
		if err := n.prepareClaim(&cmd); err != nil {
			return 0, err
		}
	}
	if cmd.Now.IsZero() {
		// Decided here, once, and carried in the log: every node applies the same time.
		cmd.Now = time.Now().UTC()
	}
	// The command is stamped with the newest format the whole fleet is known to understand, so no member is ever handed a
	// command it cannot apply. A change that needs a newer format says so in Need and waits until the fleet has it.
	have := n.EffectiveVersion()
	if cmd.Need > have {
		return 0, ErrVersionNotReady{Need: cmd.Need, Have: have}
	}
	cmd.V = have
	cmd.Need = 0 // checked above; the log records the format actually used
	if err := wrapSecrets(&cmd); err != nil {
		return 0, err
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		return 0, err
	}
	f := n.r.Apply(data, timeout)
	// Raft answers a command's future when it is applied or leadership is lost, but a command queued as the node shuts
	// down can be left unanswered for good, and so would this call, and whatever waits on it (a service closing). A node
	// that closes while the command is in flight reports that it cannot tell what became of it.
	answered := make(chan error, 1)
	go func() { answered <- f.Error() }()
	var ferr error
	select {
	case ferr = <-answered:
	case <-n.stopReady:
		return 0, ErrOutcomeUnknown
	}
	if err := ferr; err != nil {
		if errors.Is(err, raft.ErrLeadershipLost) {
			return 0, ErrOutcomeUnknown
		}
		if errors.Is(err, raft.ErrNotLeader) {
			return 0, ErrNotLeader{Leader: string(n.r.Leader())}
		}
		return 0, err
	}
	if resp, ok := f.Response().(error); ok && resp != nil {
		return f.Index(), resp
	}
	return f.Index(), nil
}

// waitApplied blocks until this node has applied the log up to index, so what a
// forwarded write changed can be read back here.
func (n *Node) waitApplied(index uint64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for n.fsm.applied.Load() < index {
		if time.Now().After(deadline) {
			return fmt.Errorf("replicated: the write was accepted but this node has not caught up with it yet")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

// catchUpTimeout bounds how long AddVoter waits for a new node to catch up
// before it gives up and leaves the node as a non-voter.
var catchUpTimeout = 30 * time.Second

// AddVoter makes another node a voting member. Call it on the leader.
//
// A voter the leader cannot reach is a risk to the whole group: in a one-node
// group the second voter is needed for every write, so a wrong address or a node
// that is not up yet would stop the fleet. When this node serves forwarding, the
// node is therefore added without a vote first, and given one only once it
// answers and has applied everything the leader had when it was added. If it
// never does, it stays a non-voter and an error says so; admit it again later.
func (n *Node) AddVoter(id, addr string) error {
	if n.r.State() != raft.Leader {
		return ErrNotLeader{Leader: string(n.r.Leader())}
	}
	if err := validAddr(addr); err != nil {
		return err
	}
	if err := n.checkCanJoin(id); err != nil {
		return err
	}
	if n.forward.Load() != nil && !n.isVoter(id) {
		if err := n.r.AddNonvoter(raft.ServerID(id), raft.ServerAddress(addr), 0, 10*time.Second).Error(); err != nil {
			return err
		}
		if err := n.waitCaughtUp(addr, n.r.LastIndex()); err != nil {
			return fmt.Errorf("replicated: node %s was added without a vote because it has not caught up (%v); admit it again once it is running", id, err)
		}
	}
	return n.r.AddVoter(raft.ServerID(id), raft.ServerAddress(addr), 0, 10*time.Second).Error()
}

// validAddr checks a Raft address is host:port with a usable port.
func validAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return fmt.Errorf("replicated: %q is not a host:port address", addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p+ForwardPortOffset > 65535 {
		return fmt.Errorf("replicated: %q has no usable port", addr)
	}
	return nil
}

// isVoter reports whether id already votes.
func (n *Node) isVoter(id string) bool {
	f := n.r.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == id {
			return s.Suffrage == raft.Voter
		}
	}
	return false
}

// waitCaughtUp polls the node at raftAddr until it has applied the log up to
// index. It can only answer once it has joined the group and trusts this node.
func (n *Node) waitCaughtUp(raftAddr string, index uint64) error {
	deadline := time.Now().Add(catchUpTimeout)
	var last error
	for time.Now().Before(deadline) {
		reply, err := n.exchange(raftAddr, forwardRequest{Status: true}, 5*time.Second)
		if err == nil && reply.Code == "" && reply.Index >= index {
			return nil
		}
		if err != nil {
			last = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	if last == nil {
		last = errors.New("it is still applying the log")
	}
	return last
}

// RemoveServer takes a node out of the group. Call it on the leader. The node
// can no longer send writes or take part in Raft, even with a certificate that
// has not expired.
func (n *Node) RemoveServer(id string) error {
	if n.r.State() != raft.Leader {
		return ErrNotLeader{Leader: string(n.r.Leader())}
	}
	return n.r.RemoveServer(raft.ServerID(id), 0, 10*time.Second).Error()
}

// isMember reports whether id is in the group's current membership.
// IsMember says whether the node called id is in the fleet's Raft group now.
func (n *Node) IsMember(id string) bool { return n.isMember(id) }

func (n *Node) isMember(id string) bool {
	f := n.r.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == id {
			return true
		}
	}
	return false
}

// idAt returns the id of the member whose Raft or forward address is addr.
func (n *Node) idAt(addr string) (string, bool) {
	f := n.r.GetConfiguration()
	if f.Error() != nil {
		return "", false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.Address) == addr {
			return string(s.ID), true
		}
		if fwd, err := ForwardAddr(string(s.Address)); err == nil && fwd == addr {
			return string(s.ID), true
		}
	}
	return "", false
}

// joining is true while this node has not been given any membership yet.
func (n *Node) joining() bool {
	f := n.r.GetConfiguration()
	return f.Error() == nil && len(f.Configuration().Servers) == 0
}

// AddNonvoter adds a node that follows the log but does not vote, for small
// nodes that should not take part in elections.
func (n *Node) AddNonvoter(id, addr string) error {
	if n.r.State() != raft.Leader {
		return ErrNotLeader{Leader: string(n.r.Leader())}
	}
	if err := n.checkCanJoin(id); err != nil {
		return err
	}
	return n.r.AddNonvoter(raft.ServerID(id), raft.ServerAddress(addr), 0, 10*time.Second).Error()
}

// Created reports whether Start formed a new group, as opposed to resuming one.
func (n *Node) Created() bool { return n.created }

// WaitLeader blocks until this node is the leader, or the timeout passes.
func (n *Node) WaitLeader(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for !n.IsLeader() {
		if time.Now().After(deadline) {
			return errors.New("replicated: no leader was elected in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// MemberIDs lists the ids of the nodes in the group's current membership.
func (n *Node) MemberIDs() ([]string, error) {
	f := n.r.GetConfiguration()
	if err := f.Error(); err != nil {
		return nil, err
	}
	var ids []string
	for _, s := range f.Configuration().Servers {
		ids = append(ids, string(s.ID))
	}
	return ids, nil
}

// ForceSnapshot takes a snapshot of this node's shared records now and lets Raft drop the log entries it covers (except
// the few it keeps for followers that are only slightly behind). The snapshot is written from the rows, so what it
// holds is sealed under the keys this node has now.
func (n *Node) ForceSnapshot() error { return n.r.Snapshot().Error() }

// IsLeader reports whether this node is the current leader.
func (n *Node) IsLeader() bool { return n.r.State() == raft.Leader }

// Leader returns the leader's Raft address, or "" when there is none.
func (n *Node) Leader() string { return string(n.r.Leader()) }

// Close stops the node.
// Halted is closed when this node meets a command written by a newer version
// than it understands and stops applying the log. HaltReason says why.
func (n *Node) Halted() <-chan struct{} { return n.fsm.haltChan() }

// HaltReason is the error that stopped this node, or nil.
func (n *Node) HaltReason() error {
	if e := n.fsm.haltErr.Load(); e != nil {
		return *e
	}
	return nil
}

func (n *Node) Close() error {
	n.closeOnce.Do(func() { close(n.stopReady) })
	if f := n.forward.Load(); f != nil {
		f.stop()
	}
	err := n.r.Shutdown().Error()
	if cerr := n.transport.Close(); err == nil {
		err = cerr
	}
	if cerr := n.logs.Close(); err == nil {
		err = cerr
	}
	return err
}

// fsm applies committed commands to the Store.
type fsm struct {
	claims claimBook
	mu     sync.Mutex
	store  Store
	// applied is the last log position whose command the store has finished
	// applying. (Raft's own applied index only says the entry was handed over.)
	applied atomic.Uint64

	// version is the newest command version this node applies (CommandVersion
	// unless a test says otherwise).
	version int
	// maxSeen is the newest command format applied from the log or restored from a snapshot.
	maxSeen atomic.Int32
	// haltOnce, halted and haltErr record that the node met a command it cannot
	// apply. From then on it applies nothing and takes no snapshot, so that on
	// restart after an upgrade it replays from where it stopped.
	haltOnce sync.Once
	halted   chan struct{}
	haltErr  atomic.Pointer[error]
}

func (f *fsm) haltChan() chan struct{} {
	f.haltOnce.Do(func() { f.halted = make(chan struct{}) })
	return f.halted
}

// halt stops this node applying the log, recording why.
func (f *fsm) halt(err error) {
	if f.haltErr.CompareAndSwap(nil, &err) {
		close(f.haltChan())
	}
}

func (f *fsm) newest() int {
	if f.version > 0 {
		return f.version
	}
	return CommandVersion
}

func (f *fsm) Apply(l *raft.Log) interface{} {
	if err := f.haltErr.Load(); err != nil {
		return *err
	}
	var cmd Command
	if err := json.Unmarshal(l.Data, &cmd); err != nil {
		f.applied.Store(l.Index)
		return fmt.Errorf("replicated: bad command: %w", err)
	}
	if cmd.V > f.newest() {
		err := fmt.Errorf("replicated: log entry %d was written by a newer version of pi-controller (command format %d, this build understands %d); this node stopped applying the fleet's log so it does not apply part of a change. Upgrade this node, then start it again", l.Index, cmd.V, f.newest())
		f.halt(err)
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.applied.Store(l.Index)
	f.seen(cmd.V)
	err := f.store.Apply(cmd)
	if err == nil && cmd.Type == CmdClaimSetting {
		f.claims.observe(cmd.Key, cmd.Value)
	}
	return err
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	if err := f.haltErr.Load(); err != nil {
		return nil, *err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := f.store.Snapshot()
	if err != nil {
		return nil, err
	}
	return snapshot(stampSnapshot(data, int(max(f.maxSeen.Load(), minVersion)))), nil
}

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	if e := f.haltErr.Load(); e != nil {
		return *e
	}
	// A snapshot from a newer version is refused before anything is written.
	var stamp struct {
		V int `json:"_version"`
	}
	if jerr := json.Unmarshal(data, &stamp); jerr == nil && stamp.V > f.newest() {
		err := fmt.Errorf("replicated: the fleet's snapshot was written by a newer version of pi-controller (command format %d, this build understands %d); this node stopped so it does not restore part of it. Upgrade this node, then start it again", stamp.V, f.newest())
		f.halt(err)
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(stamp.V)
	return f.store.Restore(data)
}

type snapshot []byte

func (s snapshot) Persist(sink raft.SnapshotSink) error {
	if _, err := sink.Write(s); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (snapshot) Release() {
	// The snapshot is an in-memory byte slice, so there is nothing to free.
}

// newTransport opens the Raft transport, over TLS when the config asks for it.
func newTransport(cfg Config, advertise *net.TCPAddr) (*raft.NetworkTransport, error) {
	if cfg.TLS == nil {
		if cfg.Listener != nil {
			return raft.NewNetworkTransport(&tcpLayer{ln: cfg.Listener, advertise: advertise}, 3, 5*time.Second, io.Discard), nil
		}
		return raft.NewTCPTransport(cfg.Addr, advertise, 3, 5*time.Second, io.Discard)
	}
	layer, err := newTLSLayer(cfg.Addr, cfg.Listener, advertise, cfg.TLS)
	if err != nil {
		return nil, err
	}
	return raft.NewNetworkTransport(layer, 3, 5*time.Second, io.Discard), nil
}

// ClaimExpecting writes a claim that replaces exactly the value the caller read (expect; nil for "no value"), however far
// this leader has got. Before writing it asks the group for a Barrier, so everything committed so far has been applied
// here, and every member then compares expect with its own stored value when it applies the claim: a leader that is
// behind, or a writer that read an older value, gets ErrClaimed and changes nothing. It returns ErrNotLeader on a
// follower. Unlike Apply it does not take the lease rules of prepareClaim into account: the caller names what it expects.
func (n *Node) ClaimExpecting(key, value string, expect *string, timeout time.Duration) error {
	if n.r.State() != raft.Leader {
		return ErrNotLeader{Leader: string(n.r.Leader())}
	}
	if owner, _, ok := parseClaim(value); key == "" || !ok || owner == "" {
		return errors.New("replicated: a claim needs a key and a value of the form owner|ttl|nonce")
	}
	if err := n.r.Barrier(timeout).Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipLost) {
			return ErrNotLeader{Leader: string(n.r.Leader())}
		}
		return err
	}
	_, err := n.applyIndex(Command{Type: CmdClaimSetting, Key: key, Value: value, Expect: expect, keepExpect: true}, timeout)
	return err
}

// Barrier waits until every entry committed so far has been applied on this leader. It returns ErrNotLeader on a
// follower.
func (n *Node) Barrier(timeout time.Duration) error {
	if n.r.State() != raft.Leader {
		return ErrNotLeader{Leader: string(n.r.Leader())}
	}
	if err := n.r.Barrier(timeout).Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipLost) {
			return ErrNotLeader{Leader: string(n.r.Leader())}
		}
		return err
	}
	return nil
}
