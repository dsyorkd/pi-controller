package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// heldListener is an address on this machine that nothing else can take, because this test holds it until the node
// that uses it starts (replicated.Config.Listener). Other packages' tests run beside this one, so an address picked by
// number, or picked by listening and closing again, can be taken in between.
func heldListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// raftFixture is a one-node group over a real database.
func raftFixture(t *testing.T) (*storage.Database, Replicator) {
	t.Helper()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ln := heldListener(t)
	n, err := replicated.Start(replicated.Config{
		ID: "a", Addr: ln.Addr().String(), Listener: ln, DataDir: filepath.Join(t.TempDir(), "raft"),
		Store: replicated.NewMultiStore(db.DB()), Bootstrap: true, Fast: true, PlaintextForTests: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	require.Eventually(t, n.IsLeader, 5*time.Second, 20*time.Millisecond)
	return db, RaftReplicator{Node: n}
}

func settingValue(t *testing.T, db *storage.Database, key string) (string, bool) {
	t.Helper()
	var s models.Setting
	if err := db.DB().Where("key = ?", key).First(&s).Error; err != nil {
		return "", false
	}
	return s.Value, true
}

func TestSettingsAndAdminGoThroughReplication(t *testing.T) {
	db, repl := raftFixture(t)

	metrics := NewMetricsService(db)
	metrics.SetReplicator(repl)
	_, err := metrics.SetSources(MetricsSources{NetdataURL: "http://10.0.0.5:19999"})
	require.NoError(t, err)
	v, ok := settingValue(t, db, settingNetdataURL)
	require.True(t, ok)
	assert.Equal(t, "http://10.0.0.5:19999", v)
	_, err = metrics.SetSources(MetricsSources{})
	require.NoError(t, err)
	_, ok = settingValue(t, db, settingNetdataURL)
	assert.False(t, ok, "an empty address forgets the source")

	unifi, err := NewUnifiService(db)
	require.NoError(t, err)
	unifi.SetReplicator(repl)
	require.NoError(t, unifi.put(settingUnifiURL, "https://u"))
	_, ok = settingValue(t, db, settingUnifiURL)
	assert.True(t, ok)
	require.NoError(t, unifi.Forget())
	_, ok = settingValue(t, db, settingUnifiURL)
	assert.False(t, ok)

	auth := NewAuthService(db, nil, logger.Default())
	auth.SetReplicator(repl)
	_, err = auth.EnsureAdmin("pw-for-test")
	require.NoError(t, err)
	var u models.User
	require.NoError(t, db.DB().Where("username = ?", DefaultAdminUsername).First(&u).Error)
	assert.Equal(t, middleware.RoleAdmin, u.Role)
	assert.NotEmpty(t, u.PasswordHash)
}

func TestJoinFlowsGoThroughReplication(t *testing.T) {
	db, repl := raftFixture(t)
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)

	// A token works once, however many nodes try it.
	plain, jt, err := join.CreateToken("lab", time.Hour)
	require.NoError(t, err)
	assert.NotZero(t, jt.ID)
	res, err := join.Join(JoinRequest{Token: plain, Name: "pi-07", IPAddress: "10.0.0.7", MACAddress: "aa:00:00:00:00:07"})
	require.NoError(t, err)
	assert.Equal(t, "pi-07", res.Node.Name)
	assert.NotEmpty(t, res.AgentToken)
	var stored models.Node
	require.NoError(t, db.DB().Where("mac_address = ?", "aa:00:00:00:00:07").First(&stored).Error)
	assert.Equal(t, res.AgentToken, stored.AgentToken)
	_, err = join.Join(JoinRequest{Token: plain, Name: "pi-08", IPAddress: "10.0.0.8", MACAddress: "aa:00:00:00:00:08"})
	assert.ErrorIs(t, err, ErrUnauthorized, "a spent token is refused")

	// A request is approved once, and the token is handed over once.
	poll, jr, err := join.CreateRequest(JoinRequest{Name: "pi-09", IPAddress: "10.0.0.9", MACAddress: "aa:00:00:00:00:09"}, "10.0.0.9")
	require.NoError(t, err)
	p, err := join.Poll(poll)
	require.NoError(t, err)
	assert.Equal(t, models.JoinRequestPending, p.Status)

	node, err := join.Approve(jr.ID)
	require.NoError(t, err)
	assert.Equal(t, "pi-09", node.Name)
	_, err = join.Approve(jr.ID)
	assert.ErrorIs(t, err, ErrConflict, "a second approval is refused")

	p, err = join.Poll(poll)
	require.NoError(t, err)
	require.NotNil(t, p.Result)
	assert.NotEmpty(t, p.Result.AgentToken)
	p, err = join.Poll(poll)
	require.NoError(t, err)
	assert.True(t, p.Collected)
	assert.Nil(t, p.Result)

	poll2, jr2, err := join.CreateRequest(JoinRequest{Name: "pi-10", IPAddress: "10.0.0.10", MACAddress: "aa:00:00:00:00:10"}, "10.0.0.10")
	require.NoError(t, err)
	require.NoError(t, join.Deny(jr2.ID))
	p, err = join.Poll(poll2)
	require.NoError(t, err)
	assert.Equal(t, models.JoinRequestDenied, p.Status)
}

func TestNodeWritesGoThroughReplication(t *testing.T) {
	db, repl := raftFixture(t)
	nodes := NewNodeService(db, logger.Default())
	nodes.SetReplicator(repl)

	n, err := nodes.Create(CreateNodeRequest{Name: "pi-11", IPAddress: "10.0.0.11", MACAddress: "aa:00:00:00:00:11", Role: models.NodeRoleWorker})
	require.NoError(t, err)
	assert.Equal(t, models.NodeStatusDiscovered, n.Status)

	// A cluster this node can belong to; membership travels by cluster name.
	require.NoError(t, repl.Replicate(replicated.Command{Type: replicated.CmdClusterUpsert, Cluster: &replicated.ClusterRecord{Name: "lab"}}))
	var cl models.Cluster
	require.NoError(t, db.DB().Where("name = ?", "lab").First(&cl).Error)

	name, status, role := "pi-11b", models.NodeStatusReady, models.NodeRoleMaster
	updated, err := nodes.Update(n.ID, UpdateNodeRequest{Name: &name, Status: &status, Role: &role, ClusterID: &cl.ID})
	require.NoError(t, err)
	assert.Equal(t, "pi-11b", updated.Name)
	assert.Equal(t, models.NodeStatusReady, updated.Status, "local state is kept")
	require.NotNil(t, updated.ClusterID)
	assert.Equal(t, cl.ID, *updated.ClusterID)
	assert.Equal(t, models.NodeRoleMaster, updated.Role)

	require.NoError(t, nodes.Delete(n.ID))
	var count int64
	require.NoError(t, db.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:11").Count(&count).Error)
	assert.Zero(t, count)

	life := NewAgentLifecycle(db, nil)
	life.SetReplicator(repl)
	m, err := nodes.Create(CreateNodeRequest{Name: "pi-12", IPAddress: "10.0.0.12", MACAddress: "aa:00:00:00:00:12", Role: models.NodeRoleWorker})
	require.NoError(t, err)
	require.NoError(t, life.Uninstall(context.Background(), m.ID))
	require.NoError(t, db.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:12").Count(&count).Error)
	assert.Zero(t, count)
}

func TestClusterWritesGoThroughReplication(t *testing.T) {
	db, repl := raftFixture(t)
	clusters := NewClusterService(db, logger.Default())
	clusters.SetReplicator(repl)

	// The node has joined, so it holds an agent token.
	require.NoError(t, repl.Replicate(replicated.Command{Type: replicated.CmdNodeUpsert, Node: &replicated.NodeIdentity{
		Name: "pi-21", IPAddress: "10.0.0.21", MACAddress: "aa:00:00:00:00:21", AgentToken: "tok",
	}}))
	var a models.Node
	require.NoError(t, db.DB().Where("mac_address = ?", "aa:00:00:00:00:21").First(&a).Error)

	c, err := clusters.Create(CreateClusterRequest{Name: "lab", Description: "first", Nodes: []ClusterNodeRequest{{NodeID: a.ID, Role: string(models.NodeRoleMaster)}}})
	require.NoError(t, err)
	assert.NotZero(t, c.ID)
	require.Len(t, c.PlannedNodes, 1)
	assert.Equal(t, a.ID, c.PlannedNodes[0].NodeID)

	desc := "second"
	c, err = clusters.Update(c.ID, UpdateClusterRequest{Description: &desc})
	require.NoError(t, err)
	assert.Equal(t, "second", c.Description)
	newName := "other"
	_, err = clusters.Update(c.ID, UpdateClusterRequest{Name: &newName})
	assert.ErrorIs(t, err, ErrInvalidInput, "a shared cluster is not renamed")

	// A column update from the K3s service is shared, and membership follows.
	k3s := NewK3sService(db, logger.Default(), nil)
	k3s.SetReplicator(repl)
	require.NoError(t, k3s.updateCluster(c.ID, map[string]interface{}{"master_endpoint": "https://10.0.0.21:6443"}))
	require.NoError(t, k3s.updateNode(a.ID, map[string]interface{}{"cluster_id": c.ID, "role": models.NodeRoleMaster, "node_name": "pi-21", "status": models.NodeStatusReady}))
	var got models.Node
	require.NoError(t, db.DB().First(&got, a.ID).Error)
	require.NotNil(t, got.ClusterID)
	assert.Equal(t, models.NodeStatusReady, got.Status)

	require.NoError(t, clusters.Delete(c.ID))
	require.NoError(t, db.DB().First(&got, a.ID).Error)
	assert.Nil(t, got.ClusterID)
	assert.Empty(t, got.NodeName)
	assert.Equal(t, models.NodeStatusDiscovered, got.Status)
	var n int64
	require.NoError(t, db.DB().Model(&models.Cluster{}).Where("name = ?", "lab").Count(&n).Error)
	assert.Zero(t, n)
}

func TestNetworkCanvasGoesThroughReplication(t *testing.T) {
	db, repl := raftFixture(t)
	require.NoError(t, repl.Replicate(replicated.Command{Type: replicated.CmdNodeUpsert, Node: &replicated.NodeIdentity{
		Name: "pi-31", IPAddress: "10.0.0.31", MACAddress: "aa:00:00:00:00:31", AgentToken: "tok",
	}}))
	var n models.Node
	require.NoError(t, db.DB().Where("mac_address = ?", "aa:00:00:00:00:31").First(&n).Error)

	objs := NewNetworkObjectService(db, nil)
	objs.SetReplicator(repl)

	vlan, err := objs.Create(&models.NetworkObject{Kind: models.NetObjVLAN, Name: "iot"})
	require.NoError(t, err)
	svc, err := objs.Create(&models.NetworkObject{Kind: models.NetObjService, Name: "dns", ParentID: &vlan.ID,
		Links: models.JSONList{"node:" + fmt.Sprint(n.ID)}})
	require.NoError(t, err)
	assert.NotEqual(t, vlan.ID, svc.ID)
	assert.Equal(t, models.JSONList{"node:" + fmt.Sprint(n.ID)}, svc.Links, "node links come back as local IDs")

	got, err := objs.Commit()
	require.NoError(t, err)
	assert.EqualValues(t, 2, got)

	svc.X = 40
	moved, err := objs.Update(svc.ID, svc)
	require.NoError(t, err)
	assert.False(t, moved.Proposed, "only moving the object leaves it saved")
	assert.Equal(t, 40.0, moved.X)

	require.NoError(t, objs.Delete(vlan.ID))
	list, err := objs.List()
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].ParentID, "an object leaves a deleted group")
	assert.ErrorIs(t, objs.Delete(vlan.ID), ErrNotFound)
}

func TestASecretBoxPicksUpAReplacedKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	box, err := NewSecretBox(path)
	require.NoError(t, err)
	sealedOld, err := box.Seal("hello")
	require.NoError(t, err)

	newKey := make([]byte, 32)
	for i := range newKey {
		newKey[i] = byte(i + 1)
	}
	require.NoError(t, os.WriteFile(path, newKey, 0o600))
	require.NoError(t, os.Chtimes(path, time.Now().Add(time.Minute), time.Now().Add(time.Minute)))

	_, err = box.Open(sealedOld)
	assert.Error(t, err, "the old key no longer opens it")
	other, err := NewSecretBox(path)
	require.NoError(t, err)
	sealedNew, err := other.Seal("hello")
	require.NoError(t, err)
	got, err := box.Open(sealedNew)
	require.NoError(t, err)
	assert.Equal(t, "hello", got)
}

func TestReplicatedJoinRefusesAKnownMACWithoutConfirmation(t *testing.T) {
	db, repl := raftFixture(t)
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)

	first, _, err := join.CreateToken("first", time.Hour)
	require.NoError(t, err)
	res, err := join.Join(JoinRequest{Token: first, Name: "pi-07", IPAddress: "10.0.0.7", MACAddress: "aa:00:00:00:00:07"})
	require.NoError(t, err)

	plain, _, err := join.CreateToken("second", time.Hour)
	require.NoError(t, err)
	_, err = join.Join(JoinRequest{Token: plain, Name: "evil", IPAddress: "10.9.9.9", MACAddress: "aa:00:00:00:00:07"})
	assert.ErrorIs(t, err, ErrConflict)
	var stored models.Node
	require.NoError(t, db.DB().First(&stored, res.Node.ID).Error)
	assert.Equal(t, "pi-07", stored.Name)
	assert.Equal(t, res.AgentToken, stored.AgentToken)
	_, err = join.Join(JoinRequest{Token: plain, Name: "pi-08", IPAddress: "10.0.0.8", MACAddress: "aa:00:00:00:00:08"})
	assert.NoError(t, err, "the refusal did not spend the token")

	_, jr, err := join.CreateRequest(JoinRequest{Name: "pi-07", IPAddress: "10.0.0.77", MACAddress: "aa:00:00:00:00:07"}, "10.0.0.77")
	require.NoError(t, err)
	_, err = join.Approve(jr.ID)
	assert.ErrorIs(t, err, ErrConflict)
	approval, err := join.ApproveRequest(jr.ID, true)
	require.NoError(t, err)
	assert.Equal(t, res.Node.ID, approval.Node.ID)

	// A token issued with allow_replace survives replication and takes over a known MAC.
	allow, _, err := join.CreateTokenFor("reflash", time.Hour, true)
	require.NoError(t, err)
	again, err := join.Join(JoinRequest{Token: allow, Name: "pi-07", IPAddress: "10.0.0.70", MACAddress: "aa:00:00:00:00:07"})
	require.NoError(t, err)
	assert.Equal(t, res.Node.ID, again.Node.ID)
	_, err = join.Join(JoinRequest{Token: allow, Name: "pi-07", IPAddress: "10.0.0.71", MACAddress: "aa:00:00:00:00:07"})
	assert.ErrorIs(t, err, ErrUnauthorized, "the allow_replace token is spent")
}

// A join that cannot be stored must not burn the token it used: the corrected
// retry with the same token still works.
func TestAFailedReplicatedJoinDoesNotBurnTheToken(t *testing.T) {
	db, repl := raftFixture(t)
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)

	first, _, err := join.CreateToken("first", time.Hour)
	require.NoError(t, err)
	_, err = join.Join(JoinRequest{Token: first, Name: "pi-a", MACAddress: "aa:00:00:00:00:01", IPAddress: "10.0.0.1"})
	require.NoError(t, err)

	second, _, err := join.CreateToken("second", time.Hour)
	require.NoError(t, err)
	_, err = join.Join(JoinRequest{Token: second, Name: "pi-a", MACAddress: "aa:00:00:00:00:02", IPAddress: "10.0.0.2"})
	require.Error(t, err, "that name is taken")
	assert.True(t, IsConflict(err) || errors.Is(err, ErrAlreadyExists), "and the caller is told so, not given a server error: %v", err)

	res, err := join.Join(JoinRequest{Token: second, Name: "pi-b", MACAddress: "aa:00:00:00:00:02", IPAddress: "10.0.0.2"})
	require.NoError(t, err, "the same token works for the corrected request")
	assert.Equal(t, "pi-b", res.Node.Name)

	_, err = join.Join(JoinRequest{Token: second, Name: "pi-c", MACAddress: "aa:00:00:00:00:03", IPAddress: "10.0.0.3"})
	assert.ErrorIs(t, err, ErrUnauthorized, "and once it has been used it is spent")
}

// A request that is denied, or already approved, must leave no node behind when
// someone tries to approve it: the node and the approval are one step in the log.
func TestReplicatedApprovalOfARequestThatIsNotWaitingStoresNoNode(t *testing.T) {
	db, repl := raftFixture(t)
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)
	nodes := func(mac string) int64 {
		var n int64
		require.NoError(t, db.DB().Model(&models.Node{}).Where("mac_address = ?", mac).Count(&n).Error)
		return n
	}

	_, denied, err := join.CreateRequest(JoinRequest{Name: "pi-d", IPAddress: "10.0.0.4", MACAddress: "aa:00:00:00:00:04"}, "10.0.0.4")
	require.NoError(t, err)
	assert.Zero(t, nodes("aa:00:00:00:00:04"), "asking to join stores no node")
	require.NoError(t, join.Deny(denied.ID))
	_, err = join.Approve(denied.ID)
	require.Error(t, err)
	assert.Zero(t, nodes("aa:00:00:00:00:04"), "a denied request is not turned into a node")

	_, ok, err := join.CreateRequest(JoinRequest{Name: "pi-e", IPAddress: "10.0.0.5", MACAddress: "aa:00:00:00:00:05"}, "10.0.0.5")
	require.NoError(t, err)
	_, err = join.Approve(ok.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, nodes("aa:00:00:00:00:05"))
	_, err = join.Approve(ok.ID)
	require.Error(t, err, "approving twice is refused")
	assert.EqualValues(t, 1, nodes("aa:00:00:00:00:05"), "and stores nothing more")
}
