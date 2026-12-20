package replicated

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func pi(name, mac, ip string) *NodeIdentity {
	return &NodeIdentity{Name: name, IPAddress: ip, MACAddress: mac, Architecture: "arm64", Model: "Pi 5", CPUCores: 4, Memory: 8 << 30, AgentToken: "tok-" + name}
}

func (m *member) nodeByMAC(mac string) (models.Node, bool) {
	var n models.Node
	if err := m.db.DB().Where("mac_address = ?", mac).First(&n).Error; err != nil {
		return n, false
	}
	return n, true
}

func TestNodeUpsertAndDeleteReachEveryNode(t *testing.T) {
	a, b, c := threeNodes(t, 18200)

	require.NoError(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.4")}, 5*time.Second))
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			n, ok := m.nodeByMAC("aa:00:00:00:00:04")
			return ok && n.Name == "pi-04" && n.AgentToken == "tok-pi-04"
		}, 5*time.Second, 50*time.Millisecond, m.id)
	}

	// An upsert for the same MAC updates the same node, not a second one.
	require.NoError(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04b", "aa:00:00:00:00:04", "10.0.0.44")}, 5*time.Second))
	require.Eventually(t, func() bool {
		n, _ := c.nodeByMAC("aa:00:00:00:00:04")
		return n.Name == "pi-04b" && n.IPAddress == "10.0.0.44"
	}, 5*time.Second, 50*time.Millisecond)
	var count int64
	c.db.DB().Model(&models.Node{}).Count(&count)
	assert.EqualValues(t, 1, count)

	require.NoError(t, a.node.Apply(Command{Type: CmdNodeDelete, Key: "aa:00:00:00:00:04"}, 5*time.Second))
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool { _, ok := m.nodeByMAC("aa:00:00:00:00:04"); return !ok }, 5*time.Second, 50*time.Millisecond, m.id)
	}
}

func TestAnUpsertKeepsLocalRuntimeFields(t *testing.T) {
	a := newMember(t, "pi-03", addr(18210), true)
	waitLeader(t, a)
	require.NoError(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.4")}, 5*time.Second))

	// This node learns locally that the node is ready and in a cluster.
	require.NoError(t, a.db.DB().Model(&models.Node{}).Where("mac_address = ?", "aa:00:00:00:00:04").
		Updates(map[string]interface{}{"status": models.NodeStatusReady, "kube_version": "v1.31"}).Error)

	require.NoError(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.9")}, 5*time.Second))
	n, _ := a.nodeByMAC("aa:00:00:00:00:04")
	assert.Equal(t, "10.0.0.9", n.IPAddress)
	assert.Equal(t, models.NodeStatusReady, n.Status, "status is local and is not overwritten")
	assert.Equal(t, "v1.31", n.KubeVersion)
}

func TestARemovedNodeCanComeBack(t *testing.T) {
	a := newMember(t, "pi-03", addr(18220), true)
	waitLeader(t, a)
	up := Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.4")}
	require.NoError(t, a.node.Apply(up, 5*time.Second))
	require.NoError(t, a.node.Apply(Command{Type: CmdNodeDelete, Key: "aa:00:00:00:00:04"}, 5*time.Second))
	require.NoError(t, a.node.Apply(up, 5*time.Second), "the soft-deleted row must not block the same machine rejoining")
	_, ok := a.nodeByMAC("aa:00:00:00:00:04")
	assert.True(t, ok)
}

func TestNodeCommandsAreValidated(t *testing.T) {
	a := newMember(t, "pi-03", addr(18230), true)
	waitLeader(t, a)
	assert.Error(t, a.node.Apply(Command{Type: CmdNodeUpsert}, 2*time.Second))
	assert.Error(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: &NodeIdentity{Name: "x"}}, 2*time.Second))
	assert.Error(t, a.node.Apply(Command{Type: CmdNodeDelete}, 2*time.Second))
}

func TestSnapshotRestoreMakesNodesMatch(t *testing.T) {
	a := newMember(t, "pi-03", addr(18240), true)
	b := newMember(t, "pi-04", addr(18241), true)
	require.NoError(t, a.store.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.4")}))
	require.NoError(t, a.store.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}))
	snap, err := a.store.Snapshot()
	require.NoError(t, err)

	// b has a node the snapshot lacks, and one it has with a stale address.
	require.NoError(t, b.store.Apply(Command{Type: CmdNodeUpsert, Node: pi("stale", "aa:00:00:00:00:99", "10.0.0.99")}))
	require.NoError(t, b.store.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.9.9.9")}))
	require.NoError(t, b.store.Restore(snap))

	_, stale := b.nodeByMAC("aa:00:00:00:00:99")
	assert.False(t, stale)
	n, _ := b.nodeByMAC("aa:00:00:00:00:04")
	assert.Equal(t, "10.0.0.4", n.IPAddress)
	v, _ := b.setting("k")
	assert.Equal(t, "v", v)
}

func TestALateJoinerCatchesUpFromTheLog(t *testing.T) {
	a := newMember(t, "pi-03", addr(18250), true)
	waitLeader(t, a)
	require.NoError(t, a.node.Apply(Command{Type: CmdNodeUpsert, Node: pi("pi-04", "aa:00:00:00:00:04", "10.0.0.4")}, 5*time.Second))

	late := newMember(t, "pi-05", addr(18251), false)
	require.NoError(t, a.node.AddVoter(late.id, late.addr))
	require.Eventually(t, func() bool { _, ok := late.nodeByMAC("aa:00:00:00:00:04"); return ok }, 5*time.Second, 50*time.Millisecond)
}
