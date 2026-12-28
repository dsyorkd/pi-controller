package services

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	defaultMonitorInterval = 30 * time.Second
	// lastSeenRefresh is how stale a Ready node's last-seen time may get before
	// the monitor writes it again.
	lastSeenRefresh    = 2 * time.Minute
	monitorCallTimeout = 15 * time.Second
)

// KubeInspector reads live state from a cluster's Kubernetes API.
// *k8s.Client satisfies it.
type KubeInspector interface {
	GetClusterInfo(ctx context.Context) (*k8s.ClusterInfo, error)
}

// KubeInspectorFactory builds an inspector from a kubeconfig.
type KubeInspectorFactory func(kubeconfig []byte) (KubeInspector, error)

// DefaultKubeInspectorFactory connects to the real Kubernetes API.
func DefaultKubeInspectorFactory(kubeconfig []byte) (KubeInspector, error) {
	l := logrus.New()
	l.SetLevel(logrus.WarnLevel)
	return k8s.NewClientFromKubeconfig(kubeconfig, l)
}

// ClusterMonitor keeps cluster and node status in step with what the
// Kubernetes API reports, so the database shows reality instead of only what
// the controller last asked for.
type ClusterMonitor struct {
	events
	db      *storage.Database
	logger  logger.Interface
	factory KubeInspectorFactory
	gate    LeaderGate

	interval time.Duration
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewClusterMonitor creates a monitor; call Start to begin polling.
func NewClusterMonitor(db *storage.Database, log logger.Interface, factory KubeInspectorFactory) *ClusterMonitor {
	if factory == nil {
		factory = DefaultKubeInspectorFactory
	}
	return &ClusterMonitor{db: db, logger: log.WithField("service", "cluster-monitor"), factory: factory, interval: defaultMonitorInterval}
}

// SetGate makes the monitor act only where g is open (the fleet leader).
func (m *ClusterMonitor) SetGate(g LeaderGate) { m.gate = g }

// Start polls in the background until Close.
func (m *ClusterMonitor) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(m.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.CheckAll(ctx)
			}
		}
	}()
}

// Close stops polling.
func (m *ClusterMonitor) Close() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
}

// CheckAll checks every cluster that is expected to be running.
func (m *ClusterMonitor) CheckAll(ctx context.Context) {
	if !m.gate.Open() {
		return
	}
	var clusters []models.Cluster
	if err := m.db.DB().Where("status IN ?", []models.ClusterStatus{models.ClusterStatusActive, models.ClusterStatusDegraded}).
		Find(&clusters).Error; err != nil {
		m.logger.WithError(err).Warn("Could not list clusters to monitor")
		return
	}
	for i := range clusters {
		if ctx.Err() != nil {
			return
		}
		m.check(ctx, &clusters[i])
	}
}

// Live returns the cluster's current state straight from its Kubernetes API.
func (m *ClusterMonitor) Live(ctx context.Context, clusterID uint) (*k8s.ClusterInfo, error) {
	var c models.Cluster
	if err := m.db.DB().First(&c, clusterID).Error; err != nil {
		return nil, notFoundOr(err, "cluster")
	}
	if c.KubeConfig == "" {
		return nil, fmt.Errorf("%w: cluster %q has no Kubernetes API yet", ErrConflict, c.Name)
	}
	info, err := m.inspect(ctx, &c)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
	}
	return info, nil
}

func (m *ClusterMonitor) inspect(ctx context.Context, c *models.Cluster) (*k8s.ClusterInfo, error) {
	raw, err := base64.StdEncoding.DecodeString(c.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("stored kubeconfig is not valid: %w", err)
	}
	info, err := m.inspectVia(ctx, raw)
	if err == nil {
		return info, nil
	}
	// The stored kubeconfig points at the first server. In an HA cluster the
	// others serve the same API, so a dead first server must not make the
	// whole cluster look unreachable.
	for _, endpoint := range otherServerEndpoints(m.db, c) {
		alt := []byte(strings.ReplaceAll(string(raw), c.MasterEndpoint, endpoint))
		if altInfo, altErr := m.inspectVia(ctx, alt); altErr == nil {
			return altInfo, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, err
}

func (m *ClusterMonitor) inspectVia(ctx context.Context, kubeconfig []byte) (*k8s.ClusterInfo, error) {
	kc, err := m.factory(kubeconfig)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, monitorCallTimeout)
	defer cancel()
	return kc.GetClusterInfo(ctx)
}

// otherServerEndpoints lists the API endpoints of the cluster's other servers.
func otherServerEndpoints(db *storage.Database, c *models.Cluster) []string {
	if !c.HA || c.MasterEndpoint == "" {
		return nil
	}
	var servers []models.Node
	if err := db.DB().Where("cluster_id = ? AND role = ?", c.ID, models.NodeRoleMaster).Find(&servers).Error; err != nil {
		return nil
	}
	var out []string
	for _, n := range servers {
		endpoint := "https://" + net.JoinHostPort(n.IPAddress, k3sAPIPort)
		if n.IPAddress != "" && endpoint != c.MasterEndpoint {
			out = append(out, endpoint)
		}
	}
	return out
}

func (m *ClusterMonitor) check(ctx context.Context, c *models.Cluster) {
	info, err := m.inspect(ctx, c)
	if err != nil {
		m.setCluster(c, models.ClusterStatusDegraded, "Kubernetes API unreachable: "+err.Error())
		return
	}

	status, msg := models.ClusterStatusActive, ""
	if info.ReadyNodes < info.TotalNodes {
		status = models.ClusterStatusDegraded
		msg = notReadyMessage(info)
	}
	m.setCluster(c, status, msg)
	m.syncNodes(c, info.Nodes)
}

func (m *ClusterMonitor) setCluster(c *models.Cluster, status models.ClusterStatus, msg string) {
	if c.Status == status && c.StatusMessage == msg {
		return
	}
	if err := storage.Relaxed(m.db.DB()).Model(&models.Cluster{}).Where("id = ?", c.ID).
		Updates(map[string]interface{}{"status": status, "status_message": msg}).Error; err != nil {
		m.logger.WithError(err).Warn("Could not record cluster status")
		return
	}
	m.logger.WithFields(map[string]interface{}{"cluster_id": c.ID, "status": status, "message": msg}).Info("Cluster status changed")
	var fresh models.Cluster
	if err := m.db.DB().First(&fresh, c.ID).Error; err == nil {
		m.publish(TopicClusters, EventClusterUpdated, &fresh)
	}
}

// syncNodes copies readiness and version from Kubernetes onto the matching
// node rows. Nodes that are being provisioned, in maintenance or failed keep
// the status the controller gave them.
func (m *ClusterMonitor) syncNodes(c *models.Cluster, kubeNodes []k8s.NodeInfo) {
	var nodes []models.Node
	if err := m.db.DB().Where("cluster_id = ?", c.ID).Find(&nodes).Error; err != nil {
		m.logger.WithError(err).Warn("Could not load cluster nodes")
		return
	}
	for i := range nodes {
		n := &nodes[i]
		kn := matchKubeNode(n, kubeNodes)
		if kn == nil {
			continue
		}
		if n.Status != models.NodeStatusReady && n.Status != models.NodeStatusNotReady {
			continue
		}
		want := models.NodeStatusNotReady
		if kn.Ready {
			want = models.NodeStatusReady
		}
		if n.Status == want && n.KubeVersion == kn.Version && n.NodeName == kn.Name {
			// Nothing to announce, but a node Kubernetes sees as Ready was seen just now.
			// Each write is a commit, and on a slow disk commits are what hold the
			// database up, so a minute-old time is left alone.
			if kn.Ready && time.Since(n.LastSeen) > lastSeenRefresh {
				m.touchLastSeen(n.ID)
			}
			continue
		}
		fields := map[string]interface{}{"status": want, "kube_version": kn.Version, "node_name": kn.Name}
		if kn.Ready {
			fields["last_seen"] = time.Now()
		}
		if err := storage.Relaxed(m.db.DB()).Model(&models.Node{}).Where("id = ?", n.ID).
			Updates(fields).Error; err != nil {
			m.logger.WithError(err).Warn("Could not record node status")
			continue
		}
		var fresh models.Node
		if err := m.db.DB().First(&fresh, n.ID).Error; err == nil {
			m.publish(TopicNodes, EventNodeUpdated, &fresh)
		}
	}
}

func (m *ClusterMonitor) touchLastSeen(id uint) {
	if err := storage.Relaxed(m.db.DB()).Model(&models.Node{}).Where("id = ?", id).Update("last_seen", time.Now()).Error; err != nil {
		m.logger.WithError(err).Warn("Could not record when the node was last seen")
	}
}

// matchKubeNode finds the Kubernetes node for a controller node: by the
// recorded Kubernetes name first, then by the node's own name (K3s names nodes
// after their hostname).
func matchKubeNode(n *models.Node, kubeNodes []k8s.NodeInfo) *k8s.NodeInfo {
	for _, want := range []string{n.NodeName, n.Name} {
		if want == "" {
			continue
		}
		for i := range kubeNodes {
			if strings.EqualFold(kubeNodes[i].Name, want) {
				return &kubeNodes[i]
			}
		}
	}
	return nil
}

// notReadyMessage says which nodes are down, such as "pi-04 not ready", or
// counts them when there are several.
func notReadyMessage(info *k8s.ClusterInfo) string {
	var down []string
	for _, n := range info.Nodes {
		if !n.Ready {
			down = append(down, n.Name)
		}
	}
	if len(down) == 1 {
		return fmt.Sprintf("%s not ready (%d of %d nodes ready)", down[0], info.ReadyNodes, info.TotalNodes)
	}
	return fmt.Sprintf("%d of %d nodes not ready", info.TotalNodes-info.ReadyNodes, info.TotalNodes)
}
