//go:build hak3s

package services

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// TestRemoveServerAgainstARealThreeServerCluster runs RemoveServer against real
// K3s servers (for example three privileged containers). It is skipped unless
// the environment names them:
//
//	PI_HA_KUBECONFIG  path to a kubeconfig whose server is the first server's address
//	PI_HA_SERVERS     "name=ip,name=ip,name=ip": the servers' Kubernetes node names and addresses
//	PI_HA_TARGET      the name of the server to remove, which the caller has stopped
//
// The ten minutes a server must be not ready are simulated by moving the
// service's clock forward; everything else is real.
func TestRemoveServerAgainstARealThreeServerCluster(t *testing.T) {
	kc, servers, target := os.Getenv("PI_HA_KUBECONFIG"), os.Getenv("PI_HA_SERVERS"), os.Getenv("PI_HA_TARGET")
	if kc == "" || servers == "" || target == "" {
		t.Skip("PI_HA_KUBECONFIG, PI_HA_SERVERS and PI_HA_TARGET are not set")
	}
	raw, err := os.ReadFile(kc) //nolint:gosec // a path the person running this chose
	require.NoError(t, err)

	f := newLifeFixture(t)
	first := ""
	var targetNode *models.Node
	f.kube = nil // the real factory below is used instead
	f.k3s.SetKube(DefaultKubeNodeFactory)
	require.NoError(t, f.db.DB().Where("1 = 1").Delete(&models.Node{}).Error)
	for i, pair := range strings.Split(servers, ",") {
		name, ip, _ := strings.Cut(pair, "=")
		if i == 0 {
			first = ip
		}
		n := f.addNode(t, name, ip, models.NodeRoleMaster)
		if name == target {
			targetNode = n
			f.agent.setDown(name, true) // the machine is gone, so is its agent
		}
	}
	require.NotNil(t, targetNode, "PI_HA_TARGET must be one of PI_HA_SERVERS")
	require.NoError(t, f.db.DB().Model(f.cluster).Updates(map[string]interface{}{
		"ha":              true,
		"master_endpoint": "https://" + first + ":6443",
		"kube_config":     base64.StdEncoding.EncodeToString(raw),
	}).Error)

	f.k3s.now = func() time.Time { return time.Now().Add(15 * time.Minute) }
	res, err := f.k3s.RemoveServer(context.Background(), targetNode.ID, RemoveServerOptions{Actor: "hak3s", Confirm: target})
	require.NoError(t, err)
	t.Logf("warnings: %v", res.Warnings)
	assert.Nil(t, f.node(t, targetNode.ID).ClusterID)

	// The same call again is refused, not repeated: the server is no longer linked.
	_, err = f.k3s.RemoveServer(context.Background(), targetNode.ID, RemoveServerOptions{Actor: "hak3s", Confirm: target})
	assert.Error(t, err)
}
