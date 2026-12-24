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
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	// The lease covers the whole call: the wait for the Node to go (2 minutes) and
	// an uninstall (up to uninstallWait) with margin.
	removeServerLeaseTTL = 15 * time.Minute
	removeServerTimeout  = 2 * time.Minute
	removeServerPoll     = time.Second
	// A server counts as dead only after Kubernetes has seen it not ready for this
	// long: a missed lease or a network blip must not qualify.
	removeServerDeadAfter = 10 * time.Minute
	// A "removal started" marker is believed for this long.
	removeServerMarkerTTL = 6 * time.Hour

	// RemoveServerUntested is part of every reply until a real cluster has been run.
	RemoveServerNote = "After removal, wipe or reinstall the machine before it is used again: K3s and its data stay on it until its agent is reached."
)

// RemoveServerOptions says how a control plane server may be removed.
type RemoveServerOptions struct {
	// Actor is who asked, for the audit record.
	Actor string
	// Confirm must be the server's name, so a stray call cannot remove one.
	Confirm string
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
func (s *K3sService) RemoveServer(ctx context.Context, nodeID uint, o RemoveServerOptions) (res RemoveServerResult, err error) {
	var node models.Node
	if err := s.db.DB().First(&node, nodeID).Error; err != nil {
		return res, notFoundOr(err, "node")
	}
	if node.ClusterID == nil || !node.IsMaster() {
		return res, fmt.Errorf("%w: node %q is not a server of a cluster", ErrConflict, node.Name)
	}
	if strings.TrimSpace(o.Confirm) != node.Name {
		return res, fmt.Errorf("%w: to remove server %q, confirm its name (confirm=%s)", ErrInvalidInput, node.Name, node.Name)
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
	res.Warnings = append(res.Warnings, RemoveServerNote,
		"This removal has been run on three K3s servers in containers but not yet on real nodes; check the cluster's other servers afterwards.")
	if len(servers)-1 == 2 {
		res.Warnings = append(res.Warnings, "Two servers are left, and a cluster of two cannot lose either: its etcd needs both to keep quorum. Add a third server.")
	}
	if o.Force {
		res.Warnings = append(res.Warnings, "A server that was still running may have re-created its Kubernetes Node before K3s was removed from it; check that it is gone.")
	}

	// One removal per cluster at a time, here and across the fleet.
	key := s.clusterLeaseKey("remove-server", cluster.ID)
	if !s.running.begin(key) {
		return res, fmt.Errorf("%w: a server of cluster %q is already being removed", ErrConflict, cluster.Name)
	}
	defer s.running.end(key)
	owner := processOwner + "/" + uuid.NewString()
	if cerr := claimLease(s.repl, key, owner, removeServerLeaseTTL); cerr != nil {
		if errors.Is(cerr, ErrClaimed) {
			return res, fmt.Errorf("%w: a server of cluster %q is already being removed", ErrConflict, cluster.Name)
		}
		return res, cerr
	}
	defer func() { _ = claimLease(s.repl, key, owner, 0) }()

	// Every attempt is on record: written now, settled when it ends.
	settle := s.auditRemoveServer(&node, cluster, o)
	defer func() { settle(err) }()

	name := node.NodeName
	if name == "" {
		name = node.Name
	}
	var agentUp bool
	if _, aerr := s.agent.K3sStatus(ctx, &node, false); aerr == nil {
		agentUp = true
	}
	markerKey := removalMarkerKey(&node)
	err = s.withKubeAvoiding(cluster, &node, func(m KubeNodeManager) error {
		members, lerr := m.ListServerNodes(ctx)
		if lerr != nil {
			return lerr
		}
		if derr := s.decideRemoval(&node, name, cluster, servers, members, agentUp, o, markerKey); derr != nil {
			return derr
		}
		// Written before the delete, to the fleet: a retry after the Node is gone
		// may only accept "not found" because this says the removal was decided.
		if perr := putSetting(s.db.DB(), s.repl, markerKey, time.Now().UTC().Format(time.RFC3339)); perr != nil {
			return perr
		}
		if derr := m.DeleteNode(ctx, name); derr != nil {
			return derr
		}
		if derr := m.DeletePiNode(ctx, name); derr != nil {
			return derr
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
	if err := deleteSettings(s.db.DB(), s.repl, markerKey); err != nil {
		s.logger.WithError(err).Warn("Could not clear the server removal marker")
	}
	s.publishCluster(cluster.ID)
	return res, nil
}

func removalMarkerKey(node *models.Node) string {
	id := node.MACAddress
	if id == "" {
		id = fmt.Sprintf("id%d", node.ID)
	}
	return "server.remove." + strings.ToLower(id)
}

// decideRemoval checks, against what Kubernetes says, that this is the server it
// is thought to be, that the cluster would keep quorum and that the server is
// dead (or forced). It changes nothing.
func (s *K3sService) decideRemoval(node *models.Node, name string, cluster *models.Cluster, servers []models.Node, members []k8s.ServerNode, agentUp bool, o RemoveServerOptions, markerKey string) error {
	started := s.removalStarted(markerKey)
	var target *k8s.ServerNode
	var others []k8s.ServerNode
	for i := range members {
		if members[i].Name == name {
			target = &members[i]
		} else {
			others = append(others, members[i])
		}
	}
	switch {
	case target == nil && !started:
		return fmt.Errorf("%w: Kubernetes has no server called %q, so it cannot be told which server this is; nothing was changed", ErrConflict, name)
	case target != nil && node.IPAddress != "" && target.InternalIP != node.IPAddress:
		return fmt.Errorf("%w: Kubernetes has a server called %q at %s, but this node is at %s; nothing was changed", ErrConflict, name, target.InternalIP, node.IPAddress)
	}
	// The cluster's own count of control plane members must be the one pi has,
	// or the quorum arithmetic is wrong (a hand-joined server, a missing record).
	want := len(servers)
	if target == nil {
		want-- // already deleted by an earlier attempt
	}
	if len(members) != want {
		return fmt.Errorf("%w: Kubernetes lists %d control plane servers for cluster %q but pi has %d; fix the difference first (a server joined by hand, or one missing here)", ErrConflict, len(members), cluster.Name, want)
	}
	live := 0
	for _, m := range others {
		if m.Ready {
			live++
		}
	}
	if live < quorum(len(servers)) {
		return fmt.Errorf("%w: cluster %q has lost quorum (%d of %d servers are ready without %q; %d are needed). Removing a member now cannot work: K3s's cluster-reset procedure is needed instead",
			ErrConflict, cluster.Name, live, len(others), node.Name, quorum(len(servers)))
	}
	if o.Force || target == nil {
		return nil
	}
	if agentUp || target.Ready {
		return fmt.Errorf("%w: server %q still looks alive (its agent answers or Kubernetes sees it ready); to remove it anyway, ask with force", ErrConflict, node.Name)
	}
	if target.ReadySince.IsZero() {
		return fmt.Errorf("%w: Kubernetes does not say how long %q has been not ready, so it is not treated as dead; ask with force if it is", ErrConflict, node.Name)
	}
	if left := removeServerDeadAfter - s.now().Sub(target.ReadySince); left > 0 {
		return fmt.Errorf("%w: server %q has been not ready only since %s; it counts as dead after %s, so try again in %s (or ask with force)",
			ErrConflict, node.Name, target.ReadySince.Format(time.RFC3339), removeServerDeadAfter, left.Round(time.Second))
	}
	return nil
}

// removalStarted says an earlier attempt decided to remove this server.
func (s *K3sService) removalStarted(key string) bool {
	var row models.Setting
	if s.db.DB().Where("key = ?", key).First(&row).Error != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, row.Value)
	return err == nil && s.now().Sub(at) < removeServerMarkerTTL
}

// auditRemoveServer writes the record of the attempt and returns what settles it.
func (s *K3sService) auditRemoveServer(node *models.Node, c *models.Cluster, o RemoveServerOptions) func(error) {
	action := "remove-server"
	if o.Force {
		action = "remove-server (force)"
	}
	actor := o.Actor
	if actor == "" {
		actor = "unknown"
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "cluster", Action: action, Target: c.Name, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		s.logger.WithError(err).Warn("Could not record a server removal")
		return func(error) {}
	}
	return func(err error) {
		cols := map[string]any{"result": models.NodeActionOK}
		if err != nil {
			cols = map[string]any{"result": models.NodeActionFailed, "detail": err.Error()}
		}
		if uerr := s.db.DB().Model(rec).Updates(cols).Error; uerr != nil {
			s.logger.WithError(uerr).Warn("Could not settle the record of a server removal")
		}
	}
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
