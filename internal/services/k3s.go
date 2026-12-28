package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	defaultK3sPollInterval = 5 * time.Second
	defaultK3sTimeout      = 20 * time.Minute
	defaultUninstallWait   = 3 * time.Minute
	k3sAPIPort             = "6443"
)

// K3sAgent installs, removes and inspects K3s through a node's agent.
// agentclient.Client satisfies it.
type K3sAgent interface {
	InstallK3s(ctx context.Context, node *models.Node, req *pb.InstallK3SRequest) error
	UninstallK3s(ctx context.Context, node *models.Node) error
	K3sStatus(ctx context.Context, node *models.Node, includeCredentials bool) (*pb.GetK3SStatusResponse, error)
}

// K3sService drives the Kubernetes lifecycle: it bootstraps a cluster on a
// server node and joins or removes workers, by asking the node agents to run
// the K3s installer and then watching them until they finish.
type K3sService struct {
	events
	replication
	db     *storage.Database
	logger logger.Interface
	agent  K3sAgent

	pollInterval  time.Duration
	timeout       time.Duration
	uninstallWait time.Duration
	kube          KubeNodeFactory
	gate          LeaderGate
	running       leases
	now           func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewK3sService creates a K3s lifecycle service that talks to agent.
func NewK3sService(db *storage.Database, log logger.Interface, agent K3sAgent) *K3sService {
	ctx, cancel := context.WithCancel(context.Background())
	return &K3sService{
		db:            db,
		logger:        log.WithField("service", "k3s"),
		agent:         agent,
		pollInterval:  defaultK3sPollInterval,
		timeout:       defaultK3sTimeout,
		uninstallWait: defaultUninstallWait,
		now:           time.Now,
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Close stops the background watchers and waits for them to exit.
func (s *K3sService) Close() {
	s.cancel()
	s.wg.Wait()
}

// Wait blocks until all running watchers have finished (used by tests).
func (s *K3sService) Wait() { s.wg.Wait() }

// DefaultK3sVersion is the K3s a new cluster gets when nobody chooses one, so a
// cluster does not start on whatever the "stable" channel is on the day. It sits
// inside the Kubernetes range cert-manager's pinned chart supports (1.34 to
// 1.38), and its server was started and reached Ready on a test machine. A
// release newer than this is chosen with the cluster's version setting.
//
// The Kubernetes client libraries (k8s.io/client-go, api, apimachinery in go.mod)
// stay on the same minor version as this default: K3s 1.34 goes with 0.34.x. A
// client works with a server one minor either side of it, so the two move
// together. When this changes, change go.mod and the "allowedVersions" limit in
// renovate.json in the same pull request; TestKubernetesClientMatchesDefaultK3s
// checks all three agree.
const DefaultK3sVersion = "v1.34.13+k3s1"

// Bootstrap installs a K3s server on the node and makes it the cluster's
// control plane. It returns once the agent has accepted the install; the
// cluster turns active, or failed, when the watcher sees the outcome.
//
// With ha, the first server starts a multi-server cluster (embedded etcd) so
// that more servers can join its control plane later. A cluster is one or the
// other for good: K3s cannot convert a single server to etcd in place.
func (s *K3sService) Bootstrap(clusterID, nodeID uint, version string, ha bool) (*models.Cluster, error) {
	var cluster models.Cluster
	if err := s.db.DB().First(&cluster, clusterID).Error; err != nil {
		return nil, notFoundOr(err, "cluster")
	}
	if nodeID == 0 {
		// Start from the control plane node chosen when the cluster was defined.
		id, ok := firstMaster(cluster.PlannedNodes)
		if !ok {
			return nil, fmt.Errorf("%w: choose the node to install the first server on", ErrInvalidInput)
		}
		nodeID = id
	}
	ha = ha || cluster.HA
	// A version chosen when the cluster was defined wins over the default; one
	// given now wins over both.
	if version == "" {
		version = cluster.Version
	}
	if version == "" {
		version = DefaultK3sVersion
	}
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return nil, notFoundOr(err, "node")
	}

	switch cluster.Status {
	case models.ClusterStatusProvisioning:
		return nil, fmt.Errorf("%w: cluster %q is already being bootstrapped", ErrConflict, cluster.Name)
	case models.ClusterStatusPending, models.ClusterStatusFailed:
		// Only a cluster that never ran, or whose install failed, may be
		// bootstrapped, and not one that still holds a running install's credentials.
		if cluster.IsBootstrapped() {
			return nil, fmt.Errorf("%w: cluster %q is already bootstrapped", ErrConflict, cluster.Name)
		}
	default:
		return nil, fmt.Errorf("%w: cluster %q is already bootstrapped", ErrConflict, cluster.Name)
	}
	if node.ClusterID != nil && *node.ClusterID != clusterID {
		return nil, fmt.Errorf("%w: node %q already belongs to another cluster", ErrConflict, node.Name)
	}
	if node.AgentToken == "" {
		return nil, fmt.Errorf("%w: node %q has not joined (no agent token)", ErrInvalidInput, node.Name)
	}

	// The status checks above can be passed by two calls at once. Only one may
	// take the cluster: the other must not run, and must not mark it failed.
	claimed, err := s.claimBootstrap(clusterID)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, fmt.Errorf("%w: cluster %q is already being bootstrapped", ErrConflict, cluster.Name)
	}
	if err := s.updateCluster(clusterID, map[string]interface{}{
		"status":         models.ClusterStatusProvisioning,
		"status_message": "installing K3s server on " + node.Name,
		"version":        version,
		"ha":             ha,
	}); err != nil {
		s.failBootstrap(clusterID, 0, err.Error())
		return nil, err
	}
	if err := s.updateNode(nodeID, map[string]interface{}{
		"status":     models.NodeStatusProvisioning,
		"role":       models.NodeRoleMaster,
		"cluster_id": clusterID,
	}); err != nil {
		s.failBootstrap(clusterID, 0, err.Error())
		return nil, err
	}

	req := &pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, Version: version, ClusterInit: ha}
	applyNetwork(req, cluster.Network)
	if err := s.agent.InstallK3s(s.ctx, &node, req); err != nil {
		s.failBootstrap(clusterID, nodeID, err.Error())
		return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}

	s.publishCluster(clusterID)
	s.publishNode(nodeID)
	// Read the cluster before the watcher starts: it may finish at once and
	// would otherwise make this reply say "active" for a bootstrap that has only
	// just been accepted.
	started, err := s.cluster(clusterID)
	if err != nil {
		return nil, err
	}
	s.watchBootstrap(clusterID, nodeID)
	return started, nil
}

// claimBootstrap takes the cluster for a bootstrap with one conditional update,
// so of two simultaneous calls only one gets it. It reports false when another
// call (or an install that is running) already holds it.
func (s *K3sService) claimBootstrap(clusterID uint) (bool, error) {
	res := s.db.DB().Model(&models.Cluster{}).
		Where("id = ? AND status IN ?", clusterID, []models.ClusterStatus{models.ClusterStatusPending, models.ClusterStatusFailed}).
		Update("status", models.ClusterStatusProvisioning)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// Join adds the node to the cluster: as a K3s agent for the worker role, or as
// another server (control plane member) for the master role, which only a
// multi-server cluster allows. The node must already be assigned to the
// cluster in the database.
func (s *K3sService) Join(node *models.Node, cluster *models.Cluster, role models.NodeRole) error {
	if !cluster.IsBootstrapped() || cluster.NodeToken == "" || cluster.MasterEndpoint == "" {
		return fmt.Errorf("%w: cluster %q has no running K3s server to join", ErrConflict, cluster.Name)
	}
	if role == models.NodeRoleMaster && !cluster.HA {
		return fmt.Errorf("%w: cluster %q was bootstrapped with a single server; create a multi-server cluster to add servers", ErrConflict, cluster.Name)
	}
	if node.AgentToken == "" {
		return fmt.Errorf("%w: node %q has not joined (no agent token)", ErrInvalidInput, node.Name)
	}
	k3sRole := pb.K3SRole_K3S_ROLE_AGENT
	if role == models.NodeRoleMaster {
		k3sRole = pb.K3SRole_K3S_ROLE_SERVER
	}
	version, err := s.versionToJoin(cluster)
	if err != nil {
		return err
	}
	req := &pb.InstallK3SRequest{
		Role:      k3sRole,
		Version:   version,
		ServerUrl: cluster.MasterEndpoint,
		Token:     cluster.NodeToken,
	}
	if k3sRole == pb.K3SRole_K3S_ROLE_SERVER {
		applyNetwork(req, cluster.Network)
	}
	if err := s.agent.InstallK3s(s.ctx, node, req); err != nil {
		return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}
	s.watchWorker(node.ID)
	return nil
}

// versionToJoin picks the K3s a joining node installs: what the cluster's
// servers run now, the lowest when they differ, so a node that joins months
// later is never newer than its servers (Kubernetes does not support that), and
// not whatever the stable channel is that day. It is saved on the cluster, so a
// cluster from before versions were recorded gets one the first time a node
// joins (and a record that is higher than what a server runs is lowered to it).
//
// A version a server reports is used only if it is a K3s release, the same
// pattern the installing agent checks; anything else counts as no answer.
//
// A server that is installed but does not answer might be older than every
// server that did, so it cannot just be skipped. The cluster's saved version
// bounds it (it is the lowest version recorded at an earlier join), so the join
// goes ahead at the lower of that and what the others report: adding a node to
// replace a dead server stays possible. With nothing saved to bound it, the join
// is refused and names the server to bring back or remove.
func (s *K3sService) versionToJoin(cluster *models.Cluster) (string, error) {
	var servers []models.Node
	if err := s.db.DB().Where("cluster_id = ? AND role = ?", cluster.ID, models.NodeRoleMaster).Find(&servers).Error; err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(s.ctx, versionProbeTimeout)
	defer cancel()
	lowest := ""
	var silent []string // servers that are there but gave no usable version
	for i := range servers {
		st, err := s.agent.K3sStatus(ctx, &servers[i], false)
		switch {
		case err != nil:
			silent = append(silent, servers[i].Name)
		case st.GetPhase() != pb.K3SPhase_K3S_PHASE_INSTALLED:
			// no K3s running on it (yet): it constrains nothing
		case !k3sVersionPattern.MatchString(st.GetVersion()):
			s.logger.WithFields(map[string]interface{}{"node": servers[i].Name, "reported": st.GetVersion()}).Warn("A server reported a K3s version that is not a K3s release; ignoring it")
			silent = append(silent, servers[i].Name)
		case lowest == "" || compareK3sVersions(st.GetVersion(), lowest) < 0:
			lowest = st.GetVersion()
		}
	}
	if len(silent) > 0 {
		saved := cluster.Version
		if !k3sVersionPattern.MatchString(saved) {
			return "", fmt.Errorf("%w: could not ask %s which K3s it runs, and nothing is saved to bound it, so the node was not started on a guess (it could end up newer than that server); bring the server back and try again, or remove it from the cluster", ErrConflict, strings.Join(silent, ", "))
		}
		if lowest == "" || compareK3sVersions(saved, lowest) < 0 {
			lowest = saved
		}
	}
	if lowest == "" {
		return "", fmt.Errorf("%w: none of cluster %q's servers reported the K3s version they run, so the node was not started on a guess (a worker newer than its servers is not supported); try again once a server is up", ErrConflict, cluster.Name)
	}
	if lowest != cluster.Version {
		if err := s.updateCluster(cluster.ID, map[string]interface{}{"version": lowest}); err != nil {
			s.logger.WithError(err).Warn("Could not record the cluster's K3s version")
		} else {
			cluster.Version = lowest
		}
	}
	return lowest, nil
}

// versionProbeTimeout bounds asking the servers which K3s they run.
var versionProbeTimeout = 20 * time.Second

// k3sVersionPattern is the release tag shape the installing agent accepts
// (internal/agent), checked here too so a bad report is never saved or sent on.
var k3sVersionPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?\+k3s\d+$`)

var k3sVersionParts = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:\+k3s(\d+))?`)

// compareK3sVersions orders K3s releases such as v1.34.13+k3s1. A version that
// cannot be read sorts as the oldest, so it is the one that gets used (the
// safe choice when mixing).
func compareK3sVersions(a, b string) int {
	va, vb := k3sVersionNumbers(a), k3sVersionNumbers(b)
	for i := range va {
		if va[i] != vb[i] {
			if va[i] < vb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func k3sVersionNumbers(v string) [4]int {
	var out [4]int
	m := k3sVersionParts.FindStringSubmatch(v)
	if m == nil {
		return out
	}
	for i := 0; i < 4; i++ {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out
}

// applyNetwork copies the cluster's networking onto a server install request.
// Every server of a cluster must be installed with the same values.
func applyNetwork(req *pb.InstallK3SRequest, n models.ClusterNetwork) {
	req.ClusterCidr = n.PodCIDR
	req.ServiceCidr = n.ServiceCIDR
	req.ClusterDns = n.ClusterDNS
	req.FlannelBackend = n.FlannelBackend
	if n.CNI == models.CNINone {
		req.FlannelBackend = "none"
	}
	req.TlsSan = n.TLSSANs
}

// joinPlanned starts the nodes chosen when the cluster was defined, now that
// its first server is running. Each node leaves the plan once it has been
// started (one at a time, not all up front), so a controller restart carries on
// with the rest instead of dropping them or starting a node twice. Extra
// servers join one at a time, each only after the previous one is up, as K3s
// recommends for etcd; workers follow together.
func (s *K3sService) joinPlanned(clusterID, bootstrapNodeID uint) {
	if !s.gate.Open() {
		return // the leader carries the plan out
	}
	cluster, err := s.cluster(clusterID)
	if err != nil || len(cluster.PlannedNodes) == 0 {
		return
	}
	plan := cluster.PlannedNodes
	if bootstrapNodeID != 0 {
		s.dropPlanned(clusterID, bootstrapNodeID)
	}
	s.watchLeased(s.clusterLeaseKey("plan", clusterID), func(ctx context.Context) {
		var workers []models.PlannedNode
		for _, p := range plan {
			if ctx.Err() != nil || !s.clusterRunning(clusterID) || !s.gate.Open() {
				return
			}
			switch {
			case p.NodeID == bootstrapNodeID:
			case p.Role == models.NodeRoleMaster:
				var node models.Node
				if s.db.DB().First(&node, p.NodeID).Error == nil && s.startedIn(&node, clusterID) {
					s.await(ctx, &node, false) // started before a restart: wait for it, then go on
					s.dropPlanned(clusterID, p.NodeID)
					continue
				}
				switch s.joinOne(cluster, p) {
				case joinStopped:
					return
				case joinStarted:
					if s.db.DB().First(&node, p.NodeID).Error == nil {
						s.await(ctx, &node, false)
					}
					s.dropPlanned(clusterID, p.NodeID)
				default:
					s.dropPlanned(clusterID, p.NodeID)
				}
			default:
				workers = append(workers, p)
			}
		}
		for _, p := range workers {
			if ctx.Err() != nil || !s.clusterRunning(clusterID) || !s.gate.Open() {
				return
			}
			var node models.Node
			if s.db.DB().First(&node, p.NodeID).Error != nil || !s.startedIn(&node, clusterID) {
				if s.joinOne(cluster, p) == joinStopped {
					return
				}
			}
			s.dropPlanned(clusterID, p.NodeID)
		}
	})
}

// clusterRunning reports whether the cluster still exists and is running, so a
// plan copied earlier is not carried out for a cluster that was deleted since.
func (s *K3sService) clusterRunning(clusterID uint) bool {
	c, err := s.cluster(clusterID)
	return err == nil && (c.Status == models.ClusterStatusActive || c.Status == models.ClusterStatusDegraded)
}

// startedIn reports whether the node was already started in the cluster:
// assigned to it and past "discovered" or "failed".
func (s *K3sService) startedIn(n *models.Node, clusterID uint) bool {
	return n.ClusterID != nil && *n.ClusterID == clusterID &&
		n.Status != models.NodeStatusDiscovered && n.Status != models.NodeStatusFailed
}

// dropPlanned takes one node out of the cluster's plan.
func (s *K3sService) dropPlanned(clusterID, nodeID uint) {
	_ = deleteSettings(s.db.DB(), s.repl, s.startedKey(clusterID, nodeID))
	c, err := s.cluster(clusterID)
	if err != nil {
		return
	}
	kept := make([]models.PlannedNode, 0, len(c.PlannedNodes))
	for _, p := range c.PlannedNodes {
		if p.NodeID != nodeID {
			kept = append(kept, p)
		}
	}
	if len(kept) == len(c.PlannedNodes) {
		return
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return
	}
	if err := s.updateCluster(clusterID, map[string]interface{}{"planned_nodes": string(b)}); err != nil {
		s.logger.WithError(err).Error("Could not update the planned nodes")
	}
}

// joinResult says what joinOne did.
type joinResult int

const (
	joinStarted joinResult = iota // the install was accepted
	joinFailed                    // it cannot be started (or failed); leave it out of the plan
	joinStopped                   // not the leader any more, or another node is starting it: stop and let the next pass decide
)

// startedKey marks, fleet-wide, that a planned node was started, until the plan
// forgets it. The status of a node is local to each serving node, so a new
// leader could not otherwise tell a node that was started from one that was not.
func (s *K3sService) startedKey(clusterID, nodeID uint) string {
	return s.clusterLeaseKey("started", clusterID) + "." + s.nodeRef(nodeID)
}

// joinOne starts one planned node. It checks that this node is still the
// leader before it claims the node and again before it calls the agent, and it
// takes a claim on the node so that two leaders in a row cannot both start it.
func (s *K3sService) joinOne(cluster *models.Cluster, p models.PlannedNode) joinResult {
	fields := map[string]interface{}{"cluster_id": cluster.ID, "node_id": p.NodeID}
	if !s.gate.Open() {
		return joinStopped
	}
	if !s.clusterRunning(cluster.ID) {
		s.logger.WithFields(fields).Warn("Cluster is gone or not running; planned node not started")
		return joinFailed
	}
	var node models.Node
	if err := s.db.DB().First(&node, p.NodeID).Error; err != nil {
		s.logger.WithFields(fields).Warn("Planned node no longer exists")
		return joinFailed
	}
	if node.ClusterID != nil && *node.ClusterID != cluster.ID {
		s.logger.WithFields(fields).Warn("Planned node joined another cluster meanwhile")
		return joinFailed
	}
	if s.repl != nil {
		var n int64
		s.db.DB().Model(&models.Setting{}).Where("key = ?", s.startedKey(cluster.ID, p.NodeID)).Count(&n)
		if n > 0 {
			return joinStarted // an earlier leader already started it
		}
	}
	claim := s.nodeLeaseKey("start", p.NodeID)
	if err := claimLease(s.repl, claim, processOwner, startClaimTTL); err != nil {
		if errors.Is(err, ErrClaimed) {
			return joinStopped
		}
		s.logger.WithError(err).WithFields(fields).Warn("Could not claim the planned node")
		return joinStopped
	}
	defer func() { _ = claimLease(s.repl, claim, processOwner, 0) }()
	if !s.gate.Open() {
		return joinStopped
	}
	if err := s.updateNode(p.NodeID, map[string]interface{}{
		"status": models.NodeStatusProvisioning, "role": p.Role, "cluster_id": cluster.ID,
	}); err != nil {
		s.logger.WithError(err).Error("Could not assign planned node")
		return joinFailed
	}
	node.ClusterID = &cluster.ID
	node.Cluster = nil
	if !s.gate.Open() {
		return joinStopped
	}
	err := s.Join(&node, cluster, p.Role)
	if err != nil {
		s.logger.WithError(err).WithFields(fields).Warn("Planned node could not join")
		if uerr := s.updateNode(p.NodeID, map[string]interface{}{"status": models.NodeStatusFailed}); uerr != nil {
			s.logger.WithError(uerr).Error("Could not record node failure")
		}
	} else if s.repl != nil {
		if perr := putSetting(s.db.DB(), s.repl, s.startedKey(cluster.ID, p.NodeID), "1"); perr != nil {
			s.logger.WithError(perr).WithFields(fields).Warn("Could not record that the planned node was started")
		}
	}
	s.publishNode(p.NodeID)
	if err != nil {
		return joinFailed
	}
	return joinStarted
}

// SetKube lets the service take nodes out of Kubernetes (drain, delete) when
// they leave a cluster. Without it only K3s is uninstalled on the node.
func (s *K3sService) SetKube(f KubeNodeFactory) { s.kube = f }

// Remove takes the node out of the cluster it was in and uninstalls K3s from it,
// in the background. The node is already unlinked in the database, so this is
// best effort: a failure is only logged (the node may be offline).
func (s *K3sService) Remove(node models.Node, clusterID uint) {
	s.watch(func(ctx context.Context) {
		if err := s.leaveKubernetes(ctx, &node, clusterID); err != nil {
			s.logger.WithFields(map[string]interface{}{"node_id": node.ID, "error": err}).
				Warn("Could not remove node from Kubernetes")
		}
		if err := s.agent.UninstallK3s(ctx, &node); err != nil {
			s.logger.WithFields(map[string]interface{}{"node_id": node.ID, "error": err}).
				Warn("Could not uninstall K3s from node")
		}
	})
}

// Teardown uninstalls K3s from every node of a cluster that was just deleted,
// in the background. The nodes are already unlinked in the database, and the
// cluster's Kubernetes API goes away with K3s, so nothing is removed from it.
func (s *K3sService) Teardown(nodes []models.Node) {
	for i := range nodes {
		node := nodes[i]
		s.watch(func(ctx context.Context) {
			if err := s.agent.UninstallK3s(ctx, &node); err != nil {
				s.logger.WithFields(map[string]interface{}{"node_id": node.ID, "error": err}).
					Warn("Could not uninstall K3s from node of deleted cluster")
			}
		})
	}
}

// DecommissionOptions says how Decommission may treat the node.
type DecommissionOptions struct {
	// AgentReachable means the node's agent answers: K3s is uninstalled
	// through it. Otherwise K3s is left and flagged for cleanup when the agent
	// comes back.
	AgentReachable bool
	// WaitForK3s holds the call until K3s is gone from the node.
	WaitForK3s bool
}

// Decommission takes a node out of its cluster: it is drained and deleted from
// Kubernetes, K3s is uninstalled from it (when its agent answers) and it is
// unlinked in the database so it can join a cluster again. A node that is not
// in a cluster is only cleaned up. Servers of an active cluster are refused:
// removing a control plane member needs care this does not take.
func (s *K3sService) Decommission(ctx context.Context, nodeID uint, o DecommissionOptions) error {
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return notFoundOr(err, "node")
	}
	clusterID := uint(0)
	if node.ClusterID != nil {
		clusterID = *node.ClusterID
	}
	if clusterID != 0 {
		var c models.Cluster
		// Fail closed: a lookup error other than "no such cluster" stops the removal.
		if err := s.db.DB().First(&c, clusterID).Error; err != nil && !IsNotFound(notFoundOr(err, "cluster")) {
			return notFoundOr(err, "cluster")
		} else if err == nil && node.IsMaster() && c.MayHaveServer() {
			return fmt.Errorf("%w: node %q is a server of cluster %q; removing a server needs server=remove, and is only possible in a high-availability cluster that keeps at least two other servers", ErrConflict, node.Name, c.Name)
		}
		if err := s.leaveKubernetes(ctx, &node, clusterID); err != nil {
			return err
		}
	}
	if o.AgentReachable {
		if err := s.uninstallK3sNow(ctx, &node, o.WaitForK3s); err != nil {
			return err
		}
	}
	return s.unlinkNode(&node, clusterID, o.AgentReachable)
}

// unlinkNode records that the node is out of its cluster so it can join one
// again. When its agent could not be asked to remove K3s, the node is flagged
// so K3s is removed as soon as the agent answers, before it can start again.
func (s *K3sService) unlinkNode(node *models.Node, clusterID uint, agentReachable bool) error {
	nodeID := node.ID
	cols := map[string]interface{}{
		"status":              models.NodeStatusDiscovered,
		"cluster_id":          nil,
		"node_name":           "",
		"kube_version":        "",
		"maintenance_until":   nil,
		"k3s_cleanup_pending": clusterID != 0 && !agentReachable,
	}
	// Written first, to the fleet: if this leader is lost before the node's agent
	// answers again, the next one still knows K3s is to be removed from it.
	if node.MACAddress != "" {
		var err error
		if pending, _ := cols["k3s_cleanup_pending"].(bool); pending {
			err = putSetting(s.db.DB(), s.repl, cleanupKey(node.MACAddress), time.Now().UTC().Format(time.RFC3339))
		} else {
			err = deleteSettings(s.db.DB(), s.repl, cleanupKey(node.MACAddress))
		}
		if err != nil {
			return err
		}
	}
	if err := s.updateNode(nodeID, cols); err != nil {
		return err
	}
	s.logger.WithFields(map[string]interface{}{"node_id": nodeID, "node_name": node.Name, "cluster_id": clusterID}).
		Info("Node taken out of its cluster")
	s.publishNode(nodeID)
	return nil
}

// leaveKubernetes drains the node and deletes it, and its PiNode, from the
// cluster's Kubernetes API. A drain that does not finish is logged and the node
// is deleted anyway: its pods are rescheduled once the node object is gone.
func (s *K3sService) leaveKubernetes(ctx context.Context, node *models.Node, clusterID uint) error {
	if s.kube == nil || clusterID == 0 {
		return nil
	}
	cluster, err := s.cluster(clusterID)
	if err != nil || cluster.KubeConfig == "" {
		return nil // the cluster is gone or never had an API: nothing to remove from
	}
	name := node.NodeName
	if name == "" {
		name = node.Name
	}
	return withKube(s.db, s.kube, cluster, func(m KubeNodeManager) error {
		if err := m.DrainNode(ctx, name); err != nil {
			s.logger.WithFields(map[string]interface{}{"node": name, "error": err}).Warn("Drain did not finish; deleting the node anyway")
		}
		if err := m.DeleteNode(ctx, name); err != nil {
			return err
		}
		return m.DeletePiNode(ctx, name)
	})
}

// uninstallK3sNow asks the agent to remove K3s and, with wait, polls until it
// is gone. K3s not being installed is fine.
func (s *K3sService) uninstallK3sNow(ctx context.Context, node *models.Node, wait bool) error {
	st, err := s.agent.K3sStatus(ctx, node, false)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}
	if k3sGone(st) {
		return nil
	}
	if st.GetPhase() != pb.K3SPhase_K3S_PHASE_UNINSTALLING {
		if err := s.agent.UninstallK3s(ctx, node); err != nil {
			return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
		}
	}
	if !wait {
		return nil
	}
	deadline := time.Now().Add(s.uninstallWait)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollInterval):
		}
		st, err := s.agent.K3sStatus(ctx, node, false)
		if err == nil && k3sGone(st) {
			return nil
		}
		if err == nil && st.GetPhase() == pb.K3SPhase_K3S_PHASE_FAILED {
			return fmt.Errorf("%w: K3s uninstall failed: %s", ErrAgentUnavailable, st.GetMessage())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: K3s was still being removed after %s", ErrAgentUnavailable, s.uninstallWait)
		}
	}
}

// k3sGone reports whether a status shows no K3s on the node.
func k3sGone(st *pb.GetK3SStatusResponse) bool {
	p := st.GetPhase()
	return p == pb.K3SPhase_K3S_PHASE_NOT_INSTALLED || p == pb.K3SPhase_K3S_PHASE_UNSPECIFIED
}

// SetGate makes Resume and the planned-node starts run only where g is open.
func (s *K3sService) SetGate(g LeaderGate) { s.gate = g }

// ResumeWhenLeader resumes interrupted installs now, or, with a gate, about
// every 30 seconds while this node is the leader. Only the leader resumes, and a
// lease per install keeps it from taking over one that a follower still runs.
func (s *K3sService) ResumeWhenLeader() {
	whileLeader(s.ctx, s.gate, resumeEvery, s.Resume)
}

// Resume restarts watchers for installs that were in flight when the
// controller last stopped. Call it through ResumeWhenLeader on a serving node.
func (s *K3sService) Resume() {
	var clusters []models.Cluster
	if err := s.db.DB().Where("status = ?", models.ClusterStatusProvisioning).Find(&clusters).Error; err != nil {
		s.logger.WithError(err).Warn("Could not look for interrupted bootstraps")
		return
	}
	for _, c := range clusters {
		var master models.Node
		err := s.db.DB().Where("cluster_id = ? AND role = ?", c.ID, models.NodeRoleMaster).First(&master).Error
		if err != nil {
			s.failBootstrap(c.ID, 0, "controller restarted and the server node is unknown")
			continue
		}
		clusterID, nodeID := c.ID, master.ID
		s.watchBootstrap(clusterID, nodeID)
	}

	// Every other node still installing, servers and workers alike, except the
	// first server of a cluster being bootstrapped, which finishBootstrap owns.
	firstServers := map[uint]bool{}
	for _, c := range clusters {
		var m models.Node
		if s.db.DB().Where("cluster_id = ? AND role = ?", c.ID, models.NodeRoleMaster).First(&m).Error == nil {
			firstServers[m.ID] = true
		}
	}
	var joining []models.Node
	if err := s.db.DB().Where("status = ? AND cluster_id IS NOT NULL", models.NodeStatusProvisioning).Find(&joining).Error; err != nil {
		s.logger.WithError(err).Warn("Could not look for interrupted node joins")
		return
	}
	for _, n := range joining {
		if firstServers[n.ID] {
			continue
		}
		s.watchWorker(n.ID)
	}

	// Planned nodes a restart left unstarted.
	var running []models.Cluster
	if err := s.db.DB().Where("status IN ?", []models.ClusterStatus{models.ClusterStatusActive, models.ClusterStatusDegraded}).Find(&running).Error; err != nil {
		return
	}
	for _, c := range running {
		if len(c.PlannedNodes) > 0 {
			s.joinPlanned(c.ID, 0)
		}
	}
}

func (s *K3sService) watch(fn func(ctx context.Context)) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn(s.ctx)
	}()
}

// await polls the node's agent until K3s is installed, failed, or the time is
// up. It returns the final status, or a message saying why it gave up.
func (s *K3sService) await(ctx context.Context, node *models.Node, withCredentials bool) (*pb.GetK3SStatusResponse, string) {
	deadline := time.NewTimer(s.timeout)
	defer deadline.Stop()
	tick := time.NewTicker(s.pollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, "controller shut down before the install finished"
		case <-deadline.C:
			return nil, "timed out waiting for K3s to install"
		case <-tick.C:
		}
		st, err := s.agent.K3sStatus(ctx, node, withCredentials)
		if err != nil {
			// The agent may be briefly unreachable while K3s starts; keep trying.
			s.logger.WithFields(map[string]interface{}{"node_id": node.ID, "error": err}).Debug("K3s status poll failed")
			continue
		}
		switch st.GetPhase() {
		case pb.K3SPhase_K3S_PHASE_INSTALLED:
			return st, ""
		case pb.K3SPhase_K3S_PHASE_FAILED:
			msg := st.GetMessage()
			if msg == "" {
				msg = "K3s install failed"
			}
			return nil, msg
		}
	}
}

func (s *K3sService) finishBootstrap(ctx context.Context, clusterID, nodeID uint) {
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		s.failBootstrap(clusterID, nodeID, "server node no longer exists")
		return
	}
	st, msg := s.await(ctx, &node, true)
	if st == nil {
		if ctx.Err() != nil {
			return // the controller is stopping; Resume picks the install up on the next start
		}
		s.failBootstrap(clusterID, nodeID, msg)
		return
	}
	if st.GetNodeToken() == "" || st.GetKubeconfig() == "" {
		s.failBootstrap(clusterID, nodeID, "K3s installed but the agent returned no credentials")
		return
	}

	endpoint := "https://" + net.JoinHostPort(node.IPAddress, k3sAPIPort)
	kubeconfig := strings.ReplaceAll(st.GetKubeconfig(), "https://127.0.0.1:"+k3sAPIPort, endpoint)

	if err := s.updateCluster(clusterID, map[string]interface{}{
		"status":          models.ClusterStatusActive,
		"status_message":  "",
		"version":         st.GetVersion(),
		"master_endpoint": endpoint,
		"node_token":      st.GetNodeToken(),
		"kube_config":     base64.StdEncoding.EncodeToString([]byte(kubeconfig)),
	}); err != nil {
		s.logger.WithError(err).Error("Could not record bootstrapped cluster")
		return
	}
	if err := s.updateNode(nodeID, map[string]interface{}{
		"status":       models.NodeStatusReady,
		"kube_version": st.GetVersion(),
	}); err != nil {
		s.logger.WithError(err).Error("Could not record bootstrapped node")
	}
	s.logger.WithFields(map[string]interface{}{"cluster_id": clusterID, "node_id": nodeID}).Info("Cluster bootstrapped")
	s.publishCluster(clusterID)
	s.publishNode(nodeID)
	s.joinPlanned(clusterID, nodeID)
}

func (s *K3sService) failBootstrap(clusterID, nodeID uint, msg string) {
	s.logger.WithFields(map[string]interface{}{"cluster_id": clusterID, "reason": msg}).Warn("Cluster bootstrap failed")
	if err := s.updateCluster(clusterID, map[string]interface{}{
		"status":         models.ClusterStatusFailed,
		"status_message": msg,
	}); err != nil {
		s.logger.WithError(err).Error("Could not record bootstrap failure")
	}
	s.publishCluster(clusterID)
	if nodeID != 0 {
		if err := s.updateNode(nodeID, map[string]interface{}{"status": models.NodeStatusFailed}); err != nil {
			s.logger.WithError(err).Error("Could not record node failure")
		}
		s.publishNode(nodeID)
	}
}

func (s *K3sService) finishWorker(ctx context.Context, nodeID uint) {
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return
	}
	st, msg := s.await(ctx, &node, false)
	if st == nil {
		if ctx.Err() != nil {
			return // the controller is stopping; Resume carries on next start
		}
		// A node removed in the meantime must not be marked failed.
		if err := s.db.DB().Model(&models.Node{}).
			Where("id = ? AND status = ?", nodeID, models.NodeStatusProvisioning).
			Update("status", models.NodeStatusFailed).Error; err != nil {
			s.logger.WithError(err).Error("Could not record worker failure")
		}
		s.logger.WithFields(map[string]interface{}{"node_id": nodeID, "reason": msg}).Warn("Worker join failed")
		s.publishNode(nodeID)
		return
	}
	if err := s.db.DB().Model(&models.Node{}).
		Where("id = ? AND status = ?", nodeID, models.NodeStatusProvisioning).
		Updates(map[string]interface{}{"status": models.NodeStatusReady, "kube_version": st.GetVersion()}).Error; err != nil {
		s.logger.WithError(err).Error("Could not record worker ready")
		return
	}
	s.publishNode(nodeID)
}

func (s *K3sService) cluster(id uint) (*models.Cluster, error) {
	var c models.Cluster
	if err := s.db.DB().First(&c, id).Error; err != nil {
		return nil, notFoundOr(err, "cluster")
	}
	return &c, nil
}

// updateCluster and updateNode write only the named columns, so a watcher can
// never overwrite changes a user made through the API in the meantime.
//
// In a fleet, the cluster definition and a node's membership are then shared
// with the other serving nodes. Status and the like stay on this node.
func (s *K3sService) updateCluster(id uint, cols map[string]interface{}) error {
	if err := models.SealColumns("clusters", id, cols, "node_token", "kube_config"); err != nil {
		return err
	}
	if err := s.db.DB().Model(&models.Cluster{}).Where("id = ?", id).Updates(cols).Error; err != nil {
		return err
	}
	if s.repl == nil {
		return nil
	}
	return shareClusterByID(s.db.DB(), s.repl, id)
}

func (s *K3sService) updateNode(id uint, cols map[string]interface{}) error {
	if err := s.db.DB().Model(&models.Node{}).Where("id = ?", id).Updates(cols).Error; err != nil {
		return err
	}
	if s.repl == nil || !touchesMembership(cols) {
		return nil
	}
	return shareMembership(s.db.DB(), s.repl, id)
}

func (s *K3sService) publishCluster(id uint) {
	if c, err := s.cluster(id); err == nil {
		s.publish(TopicClusters, EventClusterUpdated, c)
	}
}

func (s *K3sService) publishNode(id uint) {
	var n models.Node
	if err := s.db.DB().First(&n, id).Error; err == nil {
		s.publish(TopicNodes, EventNodeUpdated, &n)
	}
}

func (s *K3sService) watchBootstrap(clusterID, nodeID uint) {
	s.watchLeased(s.clusterLeaseKey("watch", clusterID), func(ctx context.Context) { s.finishBootstrap(ctx, clusterID, nodeID) })
}

func (s *K3sService) watchWorker(nodeID uint) {
	s.watchLeased(s.nodeLeaseKey("watch", nodeID), func(ctx context.Context) { s.finishWorker(ctx, nodeID) })
}
