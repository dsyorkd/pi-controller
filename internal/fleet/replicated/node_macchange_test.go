package replicated

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// A machine with a new MAC address takes over the node of the same name only when the command says so, is guarded,
// is confirmed as a replacement, and the node it names still holds that MAC address and name.
func TestANewMACTakesOverANodeOnlyWhenTheCommandSaysWhichNode(t *testing.T) {
	m := newMember(t, "solo", freeAddr(t), true)
	waitLeader(t, m)
	apply := func(c Command) error { return m.node.Apply(c, 5*time.Second) }
	require.NoError(t, apply(Command{Type: CmdNodeUpsert, Node: &NodeIdentity{Name: "pi-07", MACAddress: "aa:00:00:00:01:07", IPAddress: "10.0.0.7", AgentToken: "old"}}))
	require.NoError(t, apply(Command{Type: CmdNodeUpsert, Node: &NodeIdentity{Name: "other", MACAddress: "aa:00:00:00:01:08", IPAddress: "10.0.0.8", AgentToken: "o"}}))
	var before models.Node
	require.NoError(t, m.db.DB().Where("mac_address = ?", "aa:00:00:00:01:07").First(&before).Error)

	takeover := func(mod func(*NodeIdentity)) error {
		id := NodeIdentity{Name: "pi-07", MACAddress: "aa:00:00:00:01:99", IPAddress: "10.0.0.77", AgentToken: "new", Guard: true, Replace: true, ReplaceMAC: "aa:00:00:00:01:07"}
		mod(&id)
		return apply(Command{Type: CmdNodeUpsert, Node: &id})
	}
	// Without permission, or aimed at a node that has another name, or at one that is not there: nothing changes.
	assert.ErrorContains(t, takeover(func(i *NodeIdentity) { i.Replace = false }), ErrKnownNode.Error())
	assert.ErrorContains(t, takeover(func(i *NodeIdentity) { i.Guard = false }), ErrKnownNode.Error())
	assert.ErrorContains(t, takeover(func(i *NodeIdentity) { i.ReplaceMAC = "aa:00:00:00:01:08" }), ErrReplaceTargetChanged.Error())
	assert.ErrorContains(t, takeover(func(i *NodeIdentity) { i.ReplaceMAC = "aa:00:00:00:01:55" }), ErrReplaceTargetChanged.Error())
	// Aimed at a MAC address that is already a node.
	assert.ErrorContains(t, takeover(func(i *NodeIdentity) { i.MACAddress = "aa:00:00:00:01:08" }), ErrKnownNode.Error())
	var still models.Node
	require.NoError(t, m.db.DB().Where("mac_address = ?", "aa:00:00:00:01:07").First(&still).Error)
	assert.Equal(t, "old", still.AgentToken)

	require.NoError(t, takeover(func(*NodeIdentity) {}))
	var after models.Node
	require.NoError(t, m.db.DB().First(&after, before.ID).Error)
	assert.Equal(t, "aa:00:00:00:01:99", after.MACAddress)
	assert.Equal(t, "new", after.AgentToken)
	assert.Equal(t, "10.0.0.77", after.IPAddress)
	assert.True(t, after.TLSOnly)
	var count int64
	require.NoError(t, m.db.DB().Model(&models.Node{}).Count(&count).Error)
	assert.EqualValues(t, 2, count, "no second record for the same node")
}
