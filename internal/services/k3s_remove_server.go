package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dsyorkd/pi-controller/internal/models"
)

const (
	removeServerLeaseTTL = 5 * time.Minute
	removeServerTimeout  = 2 * time.Minute
	removeServerPoll     = time.Second
)

// RemoveServerOptions says how a control plane server may be removed.
type RemoveServerOptions struct {
	// Force removes a server that still looks alive (its agent answers, or
	// Kubernetes sees it ready). Without it only a dead server is removed.
	Force bool
}

// RemoveServerResult is what a removal leaves for the caller to know.
type RemoveServerResult struct {
	// Warnings are things to act on, such as a cluster left with two servers.
	Warnings []string `json:"warnings,omitempty"`
}

// RemoveServer takes a server out of an HA cluster. K3s drops the etcd member
// when its Node object is deleted, so this deletes the Node (and PiNode) through
// a different, live server, waits until they are gone, and only then unlinks
// the node. Every step before the unlink leaves the node linked, so a failure is
// safe to retry. A cluster that has lost quorum is refused: that needs K3s's own
// cluster-reset procedure.
func (s *K3sService) RemoveServer(ctx context.Context, nodeID uint, o RemoveServerOptions) (RemoveServerResult, error) {
	var res RemoveServerResult
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return res, notFoundOr(err, "node")
	}
	if node.ClusterID == nil || !node.IsMaster() {
		return res, fmt.Errorf("%w: node %q is not a server of a cluster", ErrConflict, node.Name)
	}
	cluster, err := s.cluster(*node.ClusterID)
	if err != nil {
		return res, err
	}
	servers, err := s.clusterServers(cluster.ID)
	if err != nil {
		return res, err
	}
	if err := checkRemovable(cluster, &node, servers); err != nil {
		return res, err
	}
	if len(servers)-1 == 2 {
		res.Warnings = append(res.Warnings, "Two servers are left, and a cluster of two cannot lose either: its etcd needs both to keep quorum. Add a third server.")
	}

	// One removal per cluster at a time, here and across the fleet.
	key := s.clusterLeaseKey("remove-server", cluster.ID)
	if !s.running.begin(key) {
		return res, fmt.Errorf("%w: a server of cluster %q is already being removed", ErrConflict, cluster.Name)
	}
	defer s.running.end(key)
	owner := processOwner + "/" + uuid.NewString()
	if err := claimLease(s.repl, key, owner, removeServerLeaseTTL); err != nil {
		if errors.Is(err, ErrClaimed) {
			return res, fmt.Errorf("%w: a server of cluster %q is already being removed", ErrConflict, cluster.Name)
		}
		return res, err
	}
	defer func() { _ = claimLease(s.repl, key, owner, 0) }()

	name := node.NodeName
	if name == "" {
		name = node.Name
	}
	others := serverNames(servers, node.ID)
	var agentUp bool
	if _, aerr := s.agent.K3sStatus(ctx, &node, false); aerr == nil {
		agentUp = true
	}
	// Decided against a live server other than the target: the stored endpoint
	// may be the dead one.
	err = s.withKubeAvoiding(cluster, &node, func(m KubeNodeManager) error {
		live := 0
		for _, n := range others {
			if notReady, qerr := m.NodeNotReady(ctx, n); qerr != nil {
				return qerr
			} else if !notReady {
				live++
			}
		}
		if live < quorum(len(servers)) {
			return fmt.Errorf("%w: cluster %q has lost quorum (%d of %d servers answer without %q; %d are needed). Removing a member now cannot work: K3s's cluster-reset procedure is needed instead",
				ErrConflict, cluster.Name, live, len(servers)-1, node.Name, quorum(len(servers)))
		}
		if !o.Force {
			notReady, qerr := m.NodeNotReady(ctx, name)
			if qerr != nil {
				return qerr
			}
			if agentUp || !notReady {
				return fmt.Errorf("%w: server %q still looks alive (its agent answers or Kubernetes sees it ready); to remove it anyway, ask with force", ErrConflict, node.Name)
			}
		}
		if err := m.DeleteNode(ctx, name); err != nil {
			return err
		}
		if err := m.DeletePiNode(ctx, name); err != nil {
			return err
		}
		return s.waitNodeGone(ctx, m, name)
	})
	if err != nil {
		return res, err
	}

	if err := s.moveEndpoint(cluster, &node); err != nil {
		return res, err
	}
	reachable := false
	if agentUp {
		// A live server taken out on purpose: remove K3s from it too. A failure
		// leaves the cleanup flagged for when the agent can be asked again.
		reachable = s.uninstallK3sNow(ctx, &node, false) == nil
	}
	if err := s.unlinkNode(&node, cluster.ID, reachable); err != nil {
		return res, err
	}
	s.publishCluster(cluster.ID)
	return res, nil
}

// checkRemovable refuses what cannot be done before anything is touched.
func checkRemovable(c *models.Cluster, node *models.Node, servers []models.Node) error {
	if !c.HA {
		return fmt.Errorf("%w: cluster %q has a single server; delete the cluster instead of removing its server", ErrConflict, c.Name)
	}
	if len(servers) < 3 {
		return fmt.Errorf("%w: cluster %q has only %d servers; removing one would leave %d, and a cluster needs at least 2 servers left", ErrConflict, c.Name, len(servers), len(servers)-1)
	}
	for _, n := range servers {
		if n.ID == node.ID {
			return nil
		}
	}
	return fmt.Errorf("%w: node %q is not a server of cluster %q", ErrConflict, node.Name, c.Name)
}

// quorum is how many of n etcd members must be up for the cluster to work.
func quorum(n int) int { return n/2 + 1 }

func (s *K3sService) clusterServers(clusterID uint) ([]models.Node, error) {
	var servers []models.Node
	err := s.db.DB().Where("cluster_id = ? AND role = ?", clusterID, models.NodeRoleMaster).Find(&servers).Error
	return servers, err
}

func serverNames(servers []models.Node, except uint) []string {
	var out []string
	for _, n := range servers {
		if n.ID == except {
			continue
		}
		name := n.NodeName
		if name == "" {
			name = n.Name
		}
		out = append(out, name)
	}
	return out
}

// withKubeAvoiding runs fn against the cluster's API through a server other than
// target, which is the one being removed and may be the one the stored kubeconfig
// points at.
func (s *K3sService) withKubeAvoiding(c *models.Cluster, target *models.Node, fn func(KubeNodeManager) error) error {
	if s.kube == nil {
		return fmt.Errorf("%w: no Kubernetes connection is configured", ErrClusterUnreachable)
	}
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil || len(raw) == 0 {
		return fmt.Errorf("%w: cluster %q has no usable kubeconfig", ErrClusterUnreachable, c.Name)
	}
	avoid := "https://" + net.JoinHostPort(target.IPAddress, k3sAPIPort)
	var attempts [][]byte
	if c.MasterEndpoint != avoid {
		attempts = append(attempts, raw)
	}
	for _, endpoint := range otherServerEndpoints(s.db, c) {
		if endpoint != avoid {
			attempts = append(attempts, []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint)))
		}
	}
	if len(attempts) == 0 {
		return fmt.Errorf("%w: no server other than %q could be asked", ErrClusterUnreachable, target.Name)
	}
	var last error
	for _, kc := range attempts {
		mgr, ferr := s.kube(kc)
		if ferr == nil {
			ferr = fn(mgr)
		}
		if ferr == nil {
			return nil
		}
		if IsConflict(ferr) || IsInvalidInput(ferr) {
			return ferr // a decision, not a connection problem
		}
		last = ferr
	}
	return fmt.Errorf("%w: %v", ErrClusterUnreachable, last)
}

func (s *K3sService) waitNodeGone(ctx context.Context, m KubeNodeManager, name string) error {
	deadline := time.Now().Add(removeServerTimeout)
	for {
		exists, err := m.NodeExists(ctx, name)
		if err == nil && !exists {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %q is still in Kubernetes after %s; nothing else was changed, so it is safe to try again", ErrConflict, name, removeServerTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(removeServerPoll):
		}
	}
}

// moveEndpoint points the cluster at a server that remains when it pointed at the
// one being removed, in the endpoint and in the stored kubeconfig.
func (s *K3sService) moveEndpoint(c *models.Cluster, removed *models.Node) error {
	gone := "https://" + net.JoinHostPort(removed.IPAddress, k3sAPIPort)
	if c.MasterEndpoint != gone {
		return nil
	}
	for _, n := range otherServerEndpoints(s.db, c) {
		if n == gone {
			continue
		}
		cols := map[string]interface{}{"master_endpoint": n}
		if raw, err := base64.StdEncoding.DecodeString(c.KubeConfig); err == nil && len(raw) > 0 {
			cols["kube_config"] = base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(string(raw), gone, n)))
		}
		return s.updateCluster(c.ID, cols)
	}
	return fmt.Errorf("%w: no other server to point cluster %q at", ErrConflict, c.Name)
}
