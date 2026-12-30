package services

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/metricshistory"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// Agent states recorded on a node.
const (
	AgentStateHealthy     = "healthy"
	AgentStateUpgrading   = "upgrading"
	AgentStateUnreachable = "unreachable"
	// AgentStateRejected means the agent answered but refused the controller
	// (a rotated token, or an agent too old for the request). That is a fault
	// to fix, not silence, so it never leads to a removal.
	AgentStateRejected = "rejected"
)

const (
	defaultWatchInterval = 30 * time.Second
	// DefaultAgentGrace is how long a node's agent may stay silent before the
	// node is taken out of its cluster.
	DefaultAgentGrace = 10 * time.Minute
	watchProbeTimeout = 8 * time.Second
	watchCallTimeout  = 3 * time.Minute
	// A pass that comes more than this many intervals after the previous one
	// (the process was stopped or starved), or a wall clock that moved this
	// much differently from the monotonic one, restarts every grace period.
	maxMissedIntervals = 3
	clockStepSlack     = time.Minute
)

// AgentWatcher keeps track of every node's agent. The watching runs on the
// control plane because a node whose agent is gone has nothing left to report
// it. It probes each agent, mirrors the result to a PiNode custom resource in
// the cluster, and takes a worker node out of its cluster once its agent has
// been silent past the grace period and the node is not in upgrade mode.
type AgentWatcher struct {
	events
	replication
	db     *storage.Database
	logger logger.Interface
	agent  K3sAgent
	decm   Decommissioner
	kube   KubeNodeFactory
	gate   LeaderGate

	wasOpen bool
	// passMu keeps the background loop and a pass called by hand (the API's
	// CheckAgents, used by tests) from running at the same time.
	passMu sync.Mutex

	// Silence is measured with the process's monotonic clock, never with saved
	// or wall-clock times: a Pi without a battery clock can read a date weeks
	// in the past at boot and step to the right one minutes later, and every
	// agent would then look as if it had been silent for weeks. heard holds,
	// for each node, the mono reading when this process last heard from its
	// agent (or first found it silent). It starts empty when this node becomes
	// the leader, on a restart, and after a gap or a clock step (see CheckAll),
	// so the grace period then starts again. The times saved on the node row
	// are for display only.
	heard    map[uint]time.Duration
	passMono time.Duration // mono reading of the pass in progress
	passed   bool
	lastMono time.Duration // mono reading and wall time at the END of the previous pass
	lastWall time.Time

	interval time.Duration
	grace    time.Duration
	now      func() time.Time // wall clock: stamps shown to people and saved on rows
	mono     func() time.Duration

	metrics      MetricsReader         // reads node metrics for the history; nil turns sampling off
	history      *metricshistory.Store // the history those readings go to
	sampleBudget time.Duration         // overall limit on one pass's metric reads; 0 means the default

	probeMu      sync.Mutex
	lastProbeErr map[uint]string // the last probe failure logged for each node

	crdMu    sync.Mutex
	crdReady map[uint]bool

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewAgentWatcher creates a watcher; call Start to begin. kube may be nil, in
// which case no PiNode resources are kept.
func NewAgentWatcher(db *storage.Database, log logger.Interface, agent K3sAgent, decm Decommissioner, kube KubeNodeFactory, grace time.Duration) *AgentWatcher {
	if grace <= 0 {
		grace = DefaultAgentGrace
	}
	started := time.Now()
	return &AgentWatcher{
		db: db, logger: log.WithField("service", "agent-watcher"), agent: agent, decm: decm, kube: kube,
		interval: defaultWatchInterval, grace: grace, now: time.Now, crdReady: map[uint]bool{},
		heard: map[uint]time.Duration{}, mono: func() time.Duration { return time.Since(started) },
	}
}

// SetClocksForTests replaces the wall clock, the steady clock and the pass interval, so a test can move time without
// waiting. Only tests call it; nothing in the configuration reaches it.
func (w *AgentWatcher) SetClocksForTests(wall func() time.Time, mono func() time.Duration, interval time.Duration) {
	w.now, w.mono, w.interval = wall, mono, interval
}

// SetGate makes the watcher act only where g is open (the fleet leader).
func (w *AgentWatcher) SetGate(g LeaderGate) { w.gate = g }

// Start watches in the background until Close.
func (w *AgentWatcher) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		t := time.NewTicker(w.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.CheckAll(ctx)
			}
		}
	}()
}

// Close stops watching.
func (w *AgentWatcher) Close() {
	if w.cancel != nil {
		w.cancel()
	}
	w.wg.Wait()
}

// probeResult is what one node's agent said.
type probeResult struct {
	node *models.Node
	st   probeStatus
}

type probeStatus struct {
	ok          bool
	rejected    bool // the agent answered, but refused or did not understand the request
	k3sNotFound bool // the agent answered and K3s is not installed
}

// answeredWithError reports whether err came from an agent that is up and
// talking: it replied with an authentication, permission or version error.
// Anything else (no route, refused connection, timeout) is silence.
func answeredWithError(err error) bool {
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied, codes.Unimplemented:
		return true
	}
	return false
}

// isLocalNode reports whether the node's address is this machine, whose own
// agent always answers and so says nothing about the network.
func isLocalNode(n *models.Node) bool {
	ip := net.ParseIP(n.IPAddress)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// CheckAll probes every node with an agent, records the outcome and acts on
// agents that have been silent too long.
func (w *AgentWatcher) CheckAll(ctx context.Context) {
	w.passMu.Lock()
	defer w.passMu.Unlock()
	if !w.gate.Open() {
		w.wasOpen, w.passed = false, false
		return // only the fleet's leader probes and removes, so a node is not removed twice
	}
	w.passMono = w.mono()
	if !w.wasOpen {
		w.wasOpen = true
		w.heard = map[uint]time.Duration{} // what this node knows of the agents' silence is only its own
	}
	w.guardAgainstGaps(w.now())
	defer func() { w.lastMono, w.lastWall = w.mono(), w.now() }() // a pass's own run time is not a gap
	var nodes []models.Node
	if err := w.db.DB().Where("agent_token <> ''").Find(&nodes).Error; err != nil {
		w.logger.WithError(err).Warn("Could not list nodes to watch")
		return
	}
	for i := range nodes {
		// A node taken out while its agent was away may have been removed by
		// another leader: the shared record says K3s is still to be cleaned off it.
		if !nodes[i].K3sCleanupPending && w.cleanupPendingShared(&nodes[i]) {
			nodes[i].K3sCleanupPending = true
		}
		// Upgrade mode may have been set on another serving node.
		if t := sharedMaintenance(w.db.DB(), nodes[i].MACAddress); t != nil &&
			(nodes[i].MaintenanceUntil == nil || t.After(*nodes[i].MaintenanceUntil)) {
			nodes[i].MaintenanceUntil = t
		}
	}
	results := w.probeAll(ctx, nodes)

	// An agent that answers, even to refuse, proves the network works. This
	// machine's own agent proves nothing, so it does not count: if no other
	// node answers, the fault is more likely this machine's network than every
	// agent at once, and nobody is removed on this evidence.
	reachable := 0
	for _, r := range results {
		if (r.st.ok || r.st.rejected) && !isLocalNode(r.node) {
			reachable++
		}
	}
	removalsAllowed := reachable > 0

	// At most one node is removed per pass, so a fault that fools the checks
	// cannot empty a cluster in one go.
	for _, r := range results {
		if ctx.Err() != nil || !w.gate.Open() {
			return // this node stopped being the leader during the pass
		}
		if w.evaluate(ctx, r, removalsAllowed) {
			removalsAllowed = false
		}
	}
	w.syncCRs(ctx)
	w.sampleMetrics(ctx, results) // last, so a node that hangs on metrics cannot delay the silence decisions above
}

// guardAgainstGaps starts every grace period again when this pass cannot be
// trusted to follow the last one: it began much later than the last one ended
// (the process was stopped or the machine slept; a slow pass, such as a removal
// that waits for the cluster, is not a gap), or the wall clock moved by a
// different amount than the monotonic clock over that time (a clock step).
func (w *AgentWatcher) guardAgainstGaps(wall time.Time) {
	if w.passed {
		gap, wallGap := w.passMono-w.lastMono, wall.Sub(w.lastWall) // from the end of the last pass to the start of this one
		switch {
		case gap > maxMissedIntervals*w.interval:
			w.logger.WithField("gap", gap.Round(time.Second).String()).Warn("The agent watcher did not run for a long time; grace periods start again")
			w.heard = map[uint]time.Duration{}
		case wallGap-gap > clockStepSlack || gap-wallGap > clockStepSlack:
			w.logger.WithField("step", (wallGap - gap).Round(time.Second).String()).Warn("The clock was stepped; grace periods start again")
			w.heard = map[uint]time.Duration{}
		}
	}
	w.passed = true
}

func (w *AgentWatcher) probeAll(ctx context.Context, nodes []models.Node) []probeResult {
	out := make([]probeResult, len(nodes))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, watchProbeTimeout)
			defer cancel()
			st, err := w.agent.K3sStatus(cctx, &nodes[i], false)
			out[i] = probeResult{node: &nodes[i]}
			switch {
			case err == nil:
				out[i].st = probeStatus{ok: true, k3sNotFound: k3sGone(st)}
			case answeredWithError(err):
				out[i].st = probeStatus{rejected: true}
				w.noteProbeFailure(&nodes[i], err)
			default:
				w.noteProbeFailure(&nodes[i], err)
			}
			if err == nil {
				w.noteProbeFailure(&nodes[i], nil)
			}
		}(i)
	}
	wg.Wait()
	return out
}

// noteProbeFailure logs why a node's agent could not be reached or refused the probe. It says it once per distinct
// reason per node (and once more when the node answers again), so a node that stays down does not fill the log, and
// a person looking at an "unreachable" node can see why.
func (w *AgentWatcher) noteProbeFailure(n *models.Node, err error) {
	w.probeMu.Lock()
	defer w.probeMu.Unlock()
	if w.lastProbeErr == nil {
		w.lastProbeErr = map[uint]string{}
	}
	prev, had := w.lastProbeErr[n.ID]
	if err == nil {
		if had {
			delete(w.lastProbeErr, n.ID)
			w.logger.WithField("node", n.Name).Info("The node's agent answers again")
		}
		return
	}
	if had && prev == err.Error() {
		return
	}
	w.lastProbeErr[n.ID] = err.Error()
	w.logger.WithField("node", n.Name).WithField("address", n.IPAddress).WithError(err).Warn("The node's agent could not be probed")
}

// silentFor is how long this process has gone without hearing from the node's
// agent, on the monotonic clock. A node it has not looked at yet is not silent.
func (w *AgentWatcher) silentFor(n *models.Node) time.Duration {
	h, ok := w.heard[n.ID]
	if !ok {
		return 0
	}
	return w.passMono - h
}

// silentSince is when the node's silence began, as a wall-clock time for
// people to read. Removal never uses it.
func (w *AgentWatcher) silentSince(n *models.Node) time.Time {
	return w.now().Add(-w.silentFor(n))
}

// evaluate records one node's probe and reports whether it removed the node.
func (w *AgentWatcher) evaluate(ctx context.Context, r probeResult, removalsAllowed bool) bool {
	n := r.node
	now := w.now()
	cols := map[string]interface{}{}
	state := AgentStateHealthy

	switch {
	case r.st.ok:
		cols["agent_seen_at"] = now
		n.AgentSeenAt = &now
		w.heard[n.ID] = w.passMono
		if n.K3sCleanupPending {
			w.finishCleanup(ctx, n, r.st.k3sNotFound)
		}
	case r.st.rejected:
		// Heard from, but not usable: not silence, so the grace clock restarts.
		cols["agent_seen_at"] = now
		n.AgentSeenAt = &now
		w.heard[n.ID] = w.passMono
		state = AgentStateRejected
	case n.AgentSeenAt == nil:
		// First look at a node we have not heard from yet, such as one that
		// was there before this feature: the silence starts counting now.
		cols["agent_seen_at"] = now
		n.AgentSeenAt = &now
		state = AgentStateUnreachable
	default:
		state = AgentStateUnreachable
	}
	if _, ok := w.heard[n.ID]; !ok {
		w.heard[n.ID] = w.passMono // silent from the first look at it in this process: the count starts now
	}

	if n.MaintenanceUntil != nil && !n.InMaintenance(now) && r.st.ok {
		cols["maintenance_until"] = nil // upgrade mode ran out and the agent is back
		n.MaintenanceUntil = nil
	}
	if n.InMaintenance(now) {
		state = AgentStateUpgrading
		w.heard[n.ID] = w.passMono // upgrade mode: the silence counts from its end
	}

	// A node is removed only when this pass's own probe of it failed: time spent in a slow pass is never silence nobody checked.
	if state == AgentStateUnreachable && removalsAllowed && w.shouldRemove(n, now) && w.kubernetesAgrees(ctx, n) {
		w.remove(ctx, n)
		return true
	}

	if n.AgentState != state {
		cols["agent_state"] = state
		n.AgentState = state
	}
	w.save(n, cols)
	return false
}

// kubernetesAgrees asks the cluster whether it also sees the node as not
// serving. A silent agent alone can be a blocked port; a node Kubernetes still
// reports Ready is working. If the cluster cannot be asked, or the node's
// Kubernetes name was never recorded (its hostname may differ from its display
// name, so "not found" would prove nothing), nothing is removed. The server
// always wires a Kubernetes client in whenever it runs this watcher.
func (w *AgentWatcher) kubernetesAgrees(ctx context.Context, n *models.Node) bool {
	if n.ClusterID == nil {
		return true
	}
	if w.kube == nil {
		return false
	}
	if n.NodeName == "" {
		w.logger.WithField("node", n.Name).Warn("Agent silent, but the node's Kubernetes name is not recorded; not removing it")
		return false
	}
	var c models.Cluster
	if err := w.db.DB().First(&c, *n.ClusterID).Error; err != nil {
		return false
	}
	name := n.NodeName
	notReady := false
	cctx, cancel := context.WithTimeout(ctx, watchProbeTimeout)
	defer cancel()
	err := withKube(w.db, w.kube, &c, func(m KubeNodeManager) error {
		var e error
		notReady, e = m.NodeNotReady(cctx, name)
		return e
	})
	if err != nil {
		w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "error": err}).
			Warn("Agent silent, but Kubernetes could not be asked; not removing the node")
		return false
	}
	if !notReady {
		w.logger.WithField("node", n.Name).Warn("Agent silent, but Kubernetes still sees the node as Ready; not removing it")
	}
	return notReady
}

// shouldRemove reports whether a silent agent has run out its grace period.
// Only worker nodes in a cluster are removed on their own: taking a control
// plane server out of a cluster needs a person.
func (w *AgentWatcher) shouldRemove(n *models.Node, now time.Time) bool {
	if n.ClusterID == nil || n.IsMaster() || n.InMaintenance(now) {
		return false
	}
	return w.silentFor(n) > w.grace
}

func (w *AgentWatcher) remove(ctx context.Context, n *models.Node) {
	if !w.gate.Open() {
		return // a removal calls the agent, which is not replicated: only the leader may
	}
	w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "node": n.Name, "since": w.silentSince(n)}).
		Warn("Agent silent past the grace period; taking the node out of its cluster")
	cctx, cancel := context.WithTimeout(ctx, watchCallTimeout)
	defer cancel()
	if err := w.decm.Decommission(cctx, n.ID, DecommissionOptions{AgentReachable: false}); err != nil {
		w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "error": err}).Warn("Could not remove node; will retry")
		return
	}
	w.save(n, map[string]interface{}{"agent_state": AgentStateUnreachable})
}

// finishCleanup removes K3s from a node that was taken out of its cluster while
// its agent was away, now that the agent answers again.
func (w *AgentWatcher) finishCleanup(ctx context.Context, n *models.Node, k3sGone bool) {
	var cur models.Node // the node may have been re-added since this pass listed it
	if err := w.db.DB().Select("cluster_id").First(&cur, n.ID).Error; err == nil {
		n.ClusterID = cur.ClusterID
	}
	if n.ClusterID != nil {
		// The node was added to a cluster again: the K3s on it is the new one.
		w.clearCleanup(n)
		return
	}
	if !k3sGone {
		// The flag stays until a later probe reports K3s gone: an accepted
		// uninstall is not a finished one.
		if err := w.agent.UninstallK3s(ctx, n); err != nil {
			w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "error": err}).Warn("Could not clean up K3s on returned node; will retry")
			return
		}
		w.logger.WithField("node", n.Name).Info("Removing K3s from a node that left its cluster while away")
		return
	}
	w.clearCleanup(n)
}

// clearCleanup records that no K3s cleanup is pending on the node, here and in
// the fleet.
func (w *AgentWatcher) clearCleanup(n *models.Node) {
	if err := deleteSettings(w.db.DB(), w.repl, cleanupKey(n.MACAddress)); err != nil {
		w.logger.WithError(err).WithField("node", n.Name).Warn("Could not record that the K3s cleanup is done; it will be tried again")
		return
	}
	if err := w.db.DB().Model(&models.Node{}).Where("id = ?", n.ID).Update("k3s_cleanup_pending", false).Error; err == nil {
		n.K3sCleanupPending = false
	}
}

// cleanupKeyPrefix starts the shared setting that says K3s must still be removed
// from a node that left its cluster while its agent was away. The flag on the
// node's row is local to the node that removed it; a new leader reads this.
const cleanupKeyPrefix = "node.cleanup."

func cleanupKey(mac string) string { return cleanupKeyPrefix + models.CanonicalMAC(mac) }

// cleanupMaxAge is how long the shared note counts. A node that left the fleet
// before its cleanup finished must not have K3s removed years later, from
// whatever its owner installed since.
const cleanupMaxAge = 30 * 24 * time.Hour

// cleanupPendingShared says whether the fleet still wants K3s removed from n.
// The note holds the time it was written. One that has expired, that cannot be
// read, or that is older than this node's registration (the machine was removed
// and enrolled again since) is deleted and ignored.
func (w *AgentWatcher) cleanupPendingShared(n *models.Node) bool {
	if n.MACAddress == "" {
		return false
	}
	key := cleanupKey(n.MACAddress)
	var row models.Setting
	if err := w.db.DB().Where("key = ?", key).First(&row).Error; err != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, row.Value)
	if err == nil && time.Since(at) < cleanupMaxAge && !at.Before(n.CreatedAt.Truncate(time.Second)) {
		return true
	}
	if derr := deleteSettings(w.db.DB(), w.repl, key); derr != nil {
		w.logger.WithError(derr).WithField("node", n.Name).Warn("Could not remove an old K3s cleanup note")
	}
	return false
}

func (w *AgentWatcher) save(n *models.Node, cols map[string]interface{}) {
	if len(cols) == 0 {
		return
	}
	if err := storage.Relaxed(w.db.DB()).Model(&models.Node{}).Where("id = ?", n.ID).Updates(cols).Error; err != nil {
		w.logger.WithError(err).Warn("Could not record agent state")
		return
	}
	if _, stateChanged := cols["agent_state"]; stateChanged {
		var fresh models.Node
		if err := w.db.DB().First(&fresh, n.ID).Error; err == nil {
			w.publish(TopicNodes, EventNodeUpdated, &fresh)
		}
	}
}

// syncCRs writes each clustered node's PiNode resource into its cluster.
func (w *AgentWatcher) syncCRs(ctx context.Context) {
	if w.kube == nil {
		return
	}
	var clusters []models.Cluster
	if err := w.db.DB().Where("status IN ? AND kube_config <> ''",
		[]models.ClusterStatus{models.ClusterStatusActive, models.ClusterStatusDegraded}).Find(&clusters).Error; err != nil {
		return
	}
	for i := range clusters {
		c := &clusters[i]
		var nodes []models.Node
		if err := w.db.DB().Where("cluster_id = ?", c.ID).Find(&nodes).Error; err != nil || len(nodes) == 0 {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, watchProbeTimeout*2)
		err := withKube(w.db, w.kube, c, func(m KubeNodeManager) error {
			if err := w.ensureCRD(cctx, c.ID, m); err != nil {
				return err
			}
			for j := range nodes {
				if err := m.SyncPiNode(cctx, w.piNodeState(&nodes[j])); err != nil {
					return err
				}
			}
			return nil
		})
		cancel()
		if err != nil {
			w.crdMu.Lock()
			delete(w.crdReady, c.ID) // reinstall the definition next time, in case that was the problem
			w.crdMu.Unlock()
			w.logger.WithFields(map[string]interface{}{"cluster": c.Name, "error": err}).Debug("Could not sync PiNode resources")
		}
	}
}

func (w *AgentWatcher) ensureCRD(ctx context.Context, clusterID uint, m KubeNodeManager) error {
	w.crdMu.Lock()
	ready := w.crdReady[clusterID]
	w.crdMu.Unlock()
	if ready {
		return nil
	}
	if err := m.EnsurePiNodeCRD(ctx); err != nil {
		return err
	}
	w.crdMu.Lock()
	w.crdReady[clusterID] = true
	w.crdMu.Unlock()
	return nil
}

func (w *AgentWatcher) piNodeState(n *models.Node) k8s.PiNodeState {
	now := w.now()
	st := k8s.PiNodeState{
		Name:             n.NodeName,
		LastHeartbeat:    n.AgentSeenAt,
		MaintenanceUntil: n.MaintenanceUntil,
		GraceSeconds:     int(w.grace.Seconds()),
		AgentReachable:   n.AgentState == AgentStateHealthy || n.AgentState == "",
	}
	if st.Name == "" {
		st.Name = n.Name
	}
	switch {
	case n.InMaintenance(now):
		st.Phase = k8s.PiNodePhaseUpgrading
		st.Message = fmt.Sprintf("upgrade mode until %s", n.MaintenanceUntil.UTC().Format(time.RFC3339))
	case n.AgentState == AgentStateRejected:
		st.Phase = k8s.PiNodePhaseUnreachable
		st.Message = "agent answered but refused the controller; check the agent's token and version"
	case n.AgentState == AgentStateUnreachable:
		st.Phase = k8s.PiNodePhaseUnreachable
		due := w.silentSince(n).Add(w.grace)
		if n.IsMaster() {
			st.Message = "agent is silent; control plane servers are not removed automatically"
		} else {
			st.RemoveAfter = &due
			st.Message = "agent is silent; the node is removed if it stays silent"
		}
	default:
		st.Phase = k8s.PiNodePhaseHealthy
	}
	return st
}
