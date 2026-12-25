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
	_, jr, err := s.CreateRequest(askToJoin("pi-07", "aa:bb:cc:00:01:99"), "203.0.113.9")
	require.NoError(t, err)
	_, err = s.ApproveRequest(jr.ID, false)
	assert.ErrorIs(t, err, ErrAlreadyExists)
	var n models.Node
	require.NoError(t, s.db.DB().Where("name = ?", "pi-07").First(&n).Error)
	assert.Equal(t, "aa:bb:cc:00:01:07", n.MACAddress, "the node is untouched")
}

func TestTheRequestListNamesTheNodeANewMACWouldTakeOver(t *testing.T) {
	s := newJoinFixture(t)
	old := joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")
	_, _, err := s.CreateRequest(askToJoin("pi-07", "aa:bb:cc:00:01:99"), "203.0.113.9")
	require.NoError(t, err)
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
	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, s.db.DB().Create(&cluster).Error)
	require.NoError(t, s.db.DB().Model(&models.Node{}).Where("id = ?", old.Node.ID).Update("cluster_id", cluster.ID).Error)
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
	assert.Equal(t, cluster.ID, *n.ClusterID)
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
	first := joinOnce(t, s, "server", "aa:bb:cc:00:01:20")
	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, s.db.DB().Create(&cluster).Error)
	require.NoError(t, s.db.DB().Model(&models.Node{}).Where("id = ?", first.Node.ID).
		Updates(map[string]interface{}{"cluster_id": cluster.ID, "role": models.NodeRoleMaster}).Error)
	_, jr, err := s.CreateRequest(askToJoin("server", "aa:bb:cc:00:01:21"), "203.0.113.9")
	require.NoError(t, err)
	_, err = s.ApproveRequest(jr.ID, true)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "cluster")
}

func TestReplaceTickedWithAnUnusedNameJustAddsTheNode(t *testing.T) {
	s := newJoinFixture(t)
	joinOnce(t, s, "pi-07", "aa:bb:cc:00:01:07")
	_, jr, err := s.CreateRequest(askToJoin("brand-new", "aa:bb:cc:00:01:55"), "203.0.113.9")
	require.NoError(t, err)
	approval, err := s.ApproveRequest(jr.ID, true)
	require.NoError(t, err)
	var count int64
	require.NoError(t, s.db.DB().Model(&models.Node{}).Count(&count).Error)
	assert.EqualValues(t, 2, count)
	assert.Equal(t, "brand-new", approval.Node.Name)
}

func settingFor(t *testing.T, s *JoinService, key string) (string, bool) {
	t.Helper()
	var st models.Setting
	require.NoError(t, s.db.DB().Where("key = ?", key).Limit(1).Find(&st).Error)
	return st.Value, st.Key != ""
}

func TestReplicatedApprovalWithReplaceMovesTheNodeToItsNewMAC(t *testing.T) {
	db, repl := raftFixture(t, "127.0.0.1:18447")
	join := NewJoinService(db, logger.Default())
	join.SetReplicator(repl)
	pins := NewAgentPins(db)
	pins.SetReplicator(repl)
	join.SetAgentPins(pins)

	first, _, err := join.CreateToken("first", time.Hour)
	require.NoError(t, err)
	old, err := join.Join(JoinRequest{Token: first, Name: "pi-07", IPAddress: "10.0.0.7", MACAddress: "aa:00:00:00:01:07"})
	require.NoError(t, err)
	require.NoError(t, pins.SetPin(old.Node.ID, fpA))

	_, jr, err := join.CreateRequest(JoinRequest{Name: "pi-07", IPAddress: "10.0.0.77", MACAddress: "aa:00:00:00:01:99", AgentCertFingerprint: fpB}, "10.0.0.77")
	require.NoError(t, err)
	_, err = join.ApproveRequest(jr.ID, false)
	assert.ErrorIs(t, err, ErrAlreadyExists, "not without Replace")

	approval, err := join.ApproveRequest(jr.ID, true)
	require.NoError(t, err)
	assert.Equal(t, old.Node.ID, approval.Node.ID)
	var n models.Node
	require.NoError(t, db.DB().First(&n, old.Node.ID).Error)
	assert.Equal(t, "aa:00:00:00:01:99", n.MACAddress)
	assert.True(t, n.TLSOnly)
	pin, ok := pins.Pin(n.ID)
	require.True(t, ok)
	assert.Equal(t, fpB, pin)
	var left int64
	require.NoError(t, db.DB().Model(&models.Setting{}).Where("key = ?", pinPrefix+"aa:00:00:00:01:07").Count(&left).Error)
	assert.Zero(t, left)
}
