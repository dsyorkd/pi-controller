package services

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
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
	db     *storage.Database
	logger logger.Interface
	agent  K3sAgent

	pollInterval time.Duration
	timeout      time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewK3sService creates a K3s lifecycle service that talks to agent.
func NewK3sService(db *storage.Database, log logger.Interface, agent K3sAgent) *K3sService {
	ctx, cancel := context.WithCancel(context.Background())
	return &K3sService{
		db:           db,
		logger:       log.WithField("service", "k3s"),
		agent:        agent,
		pollInterval: defaultK3sPollInterval,
		timeout:      defaultK3sTimeout,
		ctx:          ctx,
		cancel:       cancel,
	}
}

// Close stops the background watchers and waits for them to exit.
func (s *K3sService) Close() {
	s.cancel()
	s.wg.Wait()
}

// Wait blocks until all running watchers have finished (used by tests).
func (s *K3sService) Wait() { s.wg.Wait() }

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
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return nil, notFoundOr(err, "node")
	}

	switch cluster.Status {
	case models.ClusterStatusProvisioning:
		return nil, fmt.Errorf("%w: cluster %q is already being bootstrapped", ErrConflict, cluster.Name)
	case models.ClusterStatusActive:
		return nil, fmt.Errorf("%w: cluster %q is already bootstrapped", ErrConflict, cluster.Name)
	}
	if node.ClusterID != nil && *node.ClusterID != clusterID {
		return nil, fmt.Errorf("%w: node %q already belongs to another cluster", ErrConflict, node.Name)
	}
	if node.AgentToken == "" {
		return nil, fmt.Errorf("%w: node %q has not joined (no agent token)", ErrInvalidInput, node.Name)
	}

	if err := s.updateCluster(clusterID, map[string]interface{}{
		"status":         models.ClusterStatusProvisioning,
		"status_message": "installing K3s server on " + node.Name,
		"version":        version,
		"ha":             ha,
	}); err != nil {
		return nil, err
	}
	if err := s.updateNode(nodeID, map[string]interface{}{
		"status":     models.NodeStatusProvisioning,
		"role":       models.NodeRoleMaster,
		"cluster_id": clusterID,
	}); err != nil {
		return nil, err
	}

	req := &pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, Version: version, ClusterInit: ha}
	if err := s.agent.InstallK3s(s.ctx, &node, req); err != nil {
		s.failBootstrap(clusterID, nodeID, err.Error())
		return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}

	s.publishCluster(clusterID)
	s.publishNode(nodeID)
	s.watch(func(ctx context.Context) { s.finishBootstrap(ctx, clusterID, nodeID) })
	return s.cluster(clusterID)
}

// Join adds the node to the cluster: as a K3s agent for the worker role, or as
// another server (control plane member) for the master role, which only a
// multi-server cluster allows. The node must already be assigned to the
// cluster in the database.
func (s *K3sService) Join(node *models.Node, cluster *models.Cluster, role models.NodeRole) error {
	if !cluster.IsActive() || cluster.NodeToken == "" || cluster.MasterEndpoint == "" {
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
	req := &pb.InstallK3SRequest{
		Role:      k3sRole,
		Version:   cluster.Version,
		ServerUrl: cluster.MasterEndpoint,
		Token:     cluster.NodeToken,
	}
	if err := s.agent.InstallK3s(s.ctx, node, req); err != nil {
		return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}
	nodeID := node.ID
	s.watch(func(ctx context.Context) { s.finishWorker(ctx, nodeID) })
	return nil
}

// Remove uninstalls K3s from the node in the background. It is best effort:
// the node is already out of the cluster in the database, so a failure is only
// logged (the node may be offline).
func (s *K3sService) Remove(node models.Node) {
	s.watch(func(ctx context.Context) {
		if err := s.agent.UninstallK3s(ctx, &node); err != nil {
			s.logger.WithFields(map[string]interface{}{"node_id": node.ID, "error": err}).
				Warn("Could not uninstall K3s from node")
		}
	})
}

// Resume restarts watchers for installs that were in flight when the
// controller last stopped.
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
		s.watch(func(ctx context.Context) { s.finishBootstrap(ctx, clusterID, nodeID) })
	}

	var workers []models.Node
	if err := s.db.DB().Where("status = ? AND role = ? AND cluster_id IS NOT NULL",
		models.NodeStatusProvisioning, models.NodeRoleWorker).Find(&workers).Error; err != nil {
		s.logger.WithError(err).Warn("Could not look for interrupted worker joins")
		return
	}
	for _, n := range workers {
		nodeID := n.ID
		s.watch(func(ctx context.Context) { s.finishWorker(ctx, nodeID) })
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
func (s *K3sService) updateCluster(id uint, cols map[string]interface{}) error {
	return s.db.DB().Model(&models.Cluster{}).Where("id = ?", id).Updates(cols).Error
}

func (s *K3sService) updateNode(id uint, cols map[string]interface{}) error {
	return s.db.DB().Model(&models.Node{}).Where("id = ?", id).Updates(cols).Error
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
