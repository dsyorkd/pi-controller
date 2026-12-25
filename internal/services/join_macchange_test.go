package services

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// A machine whose MAC address changed (a new network card, a cloned VM) comes back under its old name. It is never
// taken for the old node unless an admin, who is shown which node it is, approves its request with Replace ticked.

func TestAMachineWithANewMACAndAnOldNameIsRefusedWithTheWayOut(t *testing.T) {
	s := newJoinFixture(t)
	joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")

	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: token, Name: "pi-07", MACAddress: "aa:bb:cc:00:01:99", IPAddress: "192.0.2.9"})
	assert.ErrorIs(t, err, ErrAlreadyExists)
	assert.Contains(t, err.Error(), "another MAC address")
	assert.Contains(t, err.Error(), "Replace")

	// A token that allows replacing cannot take a node over by its name: the MAC address is its proof.
	allow, _, err := s.CreateTokenFor("reflash", 0, true)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: allow, Name: "pi-07", MACAddress: "aa:bb:cc:00:01:99", IPAddress: "192.0.2.9"})
	assert.ErrorIs(t, err, ErrAlreadyExists)

	// Neither an approval without Replace.
	_, err = s.ApproveRequest(requestFor(t, s, "pi-07", "aa:bb:cc:00:01:99"), false)
	assert.ErrorIs(t, err, ErrAlreadyExists)
	var n models.Node
	require.NoError(t, s.db.DB().Where("name = ?", "pi-07").First(&n).Error)
	assert.Equal(t, "aa:bb:cc:00:01:07", n.MACAddress, "the node is untouched")
}

func TestTheRequestListNamesTheNodeANewMACWouldTakeOver(t *testing.T) {
	s := newJoinFixture(t)
	old := joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")
	requestFor(t, s, "pi-07", "aa:bb:cc:00:01:99")
	list, err := s.ListRequests()
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NotNil(t, list[0].ReplacesNode)
	assert.Equal(t, old.Node.ID, list[0].ReplacesNode.ID)
	assert.True(t, list[0].ReplacesNode.ByName)
	assert.Equal(t, "aa:bb:cc:00:01:07", list[0].ReplacesNode.MACAddress)
}

func TestApprovingWithReplaceMovesTheNodeToItsNewMAC(t *testing.T) {
	s := newJoinFixture(t)
	pins := NewAgentPins(s.db)
	s.SetAgentPins(pins)
	old := joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")
	clusterID := putInCluster(t, s, old.Node.ID, models.NodeRoleWorker)
	require.NoError(t, pins.SetPin(old.Node.ID, fpA))

	req := askToJoin("pi-07", "aa:bb:cc:00:01:99")
	req.AgentCertFingerprint = fpB
	_, jr, err := s.CreateRequest(req, "203.0.113.9")
	require.NoError(t, err)
	approval, err := s.ApproveRequest(jr.ID, true)
	require.NoError(t, err)

	assert.Equal(t, old.Node.ID, approval.Node.ID, "the same record: its cluster and role stay")
	var n models.Node
	require.NoError(t, s.db.DB().First(&n, old.Node.ID).Error)
	assert.Equal(t, "aa:bb:cc:00:01:99", n.MACAddress)
	require.NotNil(t, n.ClusterID)
	assert.Equal(t, clusterID, *n.ClusterID)
	assert.True(t, n.TLSOnly)
	pin, ok := pins.Pin(n.ID)
	require.True(t, ok)
	assert.Equal(t, fpB, pin, "the pin is the new machine's")
	_, oldPinLeft := settingFor(t, s, pinPrefix+"aa:bb:cc:00:01:07")
	assert.False(t, oldPinLeft, "nothing is kept under the old MAC address")

	// The old machine, if it is still there, can no longer join as that node: it is a new node now.
	token, _, err := s.CreateToken("", 0)
	require.NoError(t, err)
	_, err = s.Join(JoinRequest{Token: token, Name: "pi-07", MACAddress: "aa:bb:cc:00:01:07", IPAddress: "192.0.2.7"})
	assert.ErrorIs(t, err, ErrAlreadyExists)
}

func TestAServerOfAClusterIsNotTakenOverByName(t *testing.T) {
	s := newJoinFixture(t)
	putInCluster(t, s, joinOnce(t, s, "server", "aa:bb:cc:00:01:20").Node.ID, models.NodeRoleMaster)
	_, err := s.ApproveRequest(requestFor(t, s, "server", "aa:bb:cc:00:01:21"), true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "cluster")
}

func TestReplaceTickedWithAnUnusedNameJustAddsTheNode(t *testing.T) {
	s := newJoinFixture(t)
	joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")
	approval, err := s.ApproveRequest(requestFor(t, s, "brand-new", "aa:bb:cc:00:01:55"), true)
	require.NoError(t, err)
	var count int64
	require.NoError(t, s.db.DB().Model(&models.Node{}).Count(&count).Error)
	assert.EqualValues(t, 2, count)
	assert.Equal(t, "brand-new", approval.Node.Name)
}

// putInCluster puts a node into a new cluster, as a server when asked.
func putInCluster(t *testing.T, s *JoinService, id uint, role models.NodeRole) uint {
	t.Helper()
	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, s.db.DB().Create(&cluster).Error)
	require.NoError(t, s.db.DB().Model(&models.Node{}).Where("id = ?", id).
		Updates(map[string]interface{}{"cluster_id": cluster.ID, "role": role}).Error)
	return cluster.ID
}

// requestFor asks to join under a name from a MAC address and returns the request's ID.
func requestFor(t *testing.T, s *JoinService, name, mac string) uint {
	t.Helper()
	_, jr, err := s.CreateRequest(askToJoin(name, mac), "203.0.113.9")
	require.NoError(t, err)
	return jr.ID
}

func settingFor(t *testing.T, s *JoinService, key string) (string, bool) {
	t.Helper()
	var st models.Setting
	require.NoError(t, s.db.DB().Where("key = ?", key).Limit(1).Find(&st).Error)
	return st.Value, st.Key != ""
}

func TestReplicatedApprovalRefusesToMoveANodeToANewMACAndChangesNothing(t *testing.T) {
	db, repl := raftFixture(t, "127.0.0.1:18447")
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)

	first, _, err := join.CreateToken("first", time.Hour)
	require.NoError(t, err)
	old, err := join.Join(JoinRequest{Token: first, Name: "pi-07", IPAddress: "10.0.0.7", MACAddress: "aa:00:00:00:01:07"})
	require.NoError(t, err)

	_, jr, err := join.CreateRequest(JoinRequest{Name: "pi-07", IPAddress: "10.0.0.77", MACAddress: "aa:00:00:00:01:99"}, "10.0.0.77")
	require.NoError(t, err)
	for _, replace := range []bool{false, true} {
		_, err = join.ApproveRequest(jr.ID, replace)
		require.Error(t, err)
	}
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "older build")

	var n models.Node
	require.NoError(t, db.DB().First(&n, old.Node.ID).Error)
	assert.Equal(t, "aa:00:00:00:01:07", n.MACAddress, "the node is untouched")
	var count int64
	require.NoError(t, db.DB().Model(&models.Node{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}
