package services

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// Agent states recorded on a node.
const (
	AgentStateHealthy     = "healthy"
	AgentStateUpgrading   = "upgrading"
	AgentStateUnreachable = "unreachable"
)

const (
	defaultWatchInterval = 30 * time.Second
	// DefaultAgentGrace is how long a node's agent may stay silent before the
	// node is taken out of its cluster.
	DefaultAgentGrace = 10 * time.Minute
	watchProbeTimeout = 8 * time.Second
	watchCallTimeout  = 3 * time.Minute
)

// AgentWatcher keeps track of every node's agent. The watching runs on the
// control plane because a node whose agent is gone has nothing left to report
// it. It probes each agent, mirrors the result to a PiNode custom resource in
// the cluster, and takes a worker node out of its cluster once its agent has
// been silent past the grace period and the node is not in upgrade mode.
type AgentWatcher struct {
	events
	db     *storage.Database
	logger logger.Interface
	agent  K3sAgent
	decm   Decommissioner
	kube   KubeNodeFactory

	interval time.Duration
	grace    time.Duration
	now      func() time.Time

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
	return &AgentWatcher{
		db: db, logger: log.WithField("service", "agent-watcher"), agent: agent, decm: decm, kube: kube,
		interval: defaultWatchInterval, grace: grace, now: time.Now, crdReady: map[uint]bool{},
	}
}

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
	k3sNotFound bool // the agent answered and K3s is not installed
}

// CheckAll probes every node with an agent, records the outcome and acts on
// agents that have been silent too long.
func (w *AgentWatcher) CheckAll(ctx context.Context) {
	var nodes []models.Node
	if err := w.db.DB().Where("agent_token <> ''").Find(&nodes).Error; err != nil {
		w.logger.WithError(err).Warn("Could not list nodes to watch")
		return
	}
	results := w.probeAll(ctx, nodes)

	reachable := 0
	for _, r := range results {
		if r.st.ok {
			reachable++
		}
	}
	// If nothing answers, the fault is more likely this machine's network than
	// every agent at once, so nobody is removed on this evidence.
	removalsAllowed := reachable > 0

	for _, r := range results {
		if ctx.Err() != nil {
			return
		}
		w.evaluate(ctx, r, removalsAllowed)
	}
	w.syncCRs(ctx)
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
			if err == nil {
				out[i].st = probeStatus{ok: true, k3sNotFound: k3sGone(st)}
			}
		}(i)
	}
	wg.Wait()
	return out
}

// silentSince is when the node's silence counts from: its last answer, or the
// end of upgrade mode if that is later.
func silentSince(n *models.Node) time.Time {
	var t time.Time
	if n.AgentSeenAt != nil {
		t = *n.AgentSeenAt
	}
	if n.MaintenanceUntil != nil && n.MaintenanceUntil.After(t) {
		t = *n.MaintenanceUntil
	}
	return t
}

func (w *AgentWatcher) evaluate(ctx context.Context, r probeResult, removalsAllowed bool) {
	n := r.node
	now := w.now()
	cols := map[string]interface{}{}
	state := AgentStateHealthy

	switch {
	case r.st.ok:
		cols["agent_seen_at"] = now
		n.AgentSeenAt = &now
		if n.K3sCleanupPending {
			w.finishCleanup(ctx, n, r.st.k3sNotFound)
		}
	case n.AgentSeenAt == nil:
		// First look at a node we have not heard from yet, such as one that
		// was there before this feature: the silence starts counting now.
		cols["agent_seen_at"] = now
		n.AgentSeenAt = &now
		state = AgentStateUnreachable
	default:
		state = AgentStateUnreachable
	}

	if n.MaintenanceUntil != nil && !n.InMaintenance(now) && r.st.ok {
		cols["maintenance_until"] = nil // upgrade mode ran out and the agent is back
		n.MaintenanceUntil = nil
	}
	if n.InMaintenance(now) {
		state = AgentStateUpgrading
	}

	if state == AgentStateUnreachable && removalsAllowed && w.shouldRemove(n, now) {
		w.remove(ctx, n)
		return
	}

	if n.AgentState != state {
		cols["agent_state"] = state
		n.AgentState = state
	}
	w.save(n, cols)
}

// shouldRemove reports whether a silent agent has run out its grace period.
// Only worker nodes in a cluster are removed on their own: taking a control
// plane server out of a cluster needs a person.
func (w *AgentWatcher) shouldRemove(n *models.Node, now time.Time) bool {
	if n.ClusterID == nil || n.IsMaster() || n.InMaintenance(now) {
		return false
	}
	return now.After(silentSince(n).Add(w.grace))
}

func (w *AgentWatcher) remove(ctx context.Context, n *models.Node) {
	w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "node": n.Name, "since": silentSince(n)}).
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
	if !k3sGone {
		if err := w.agent.UninstallK3s(ctx, n); err != nil {
			w.logger.WithFields(map[string]interface{}{"node_id": n.ID, "error": err}).Warn("Could not clean up K3s on returned node; will retry")
			return
		}
		w.logger.WithField("node", n.Name).Info("Removed K3s from a node that left its cluster while away")
	}
	if err := w.db.DB().Model(&models.Node{}).Where("id = ?", n.ID).Update("k3s_cleanup_pending", false).Error; err == nil {
		n.K3sCleanupPending = false
	}
}

func (w *AgentWatcher) save(n *models.Node, cols map[string]interface{}) {
	if len(cols) == 0 {
		return
	}
	if err := w.db.DB().Model(&models.Node{}).Where("id = ?", n.ID).Updates(cols).Error; err != nil {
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
	case n.AgentState == AgentStateUnreachable:
		st.Phase = k8s.PiNodePhaseUnreachable
		due := silentSince(n).Add(w.grace)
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
