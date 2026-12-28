package replicated

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// idempotentCommands may be sent again after a leader change: running one twice leaves the same state. A
// command that is not listed here (a token use, a claim, a consume, a request step) is sent once, to the member
// named, because a retry after "outcome unknown" could apply it twice and hide a real double write.
var idempotentCommands = map[string]bool{
	CmdSetSetting: true, CmdDeleteSetting: true, CmdNodeUpsert: true, CmdNodeDelete: true, CmdNodeAssign: true,
	CmdClusterUpsert: true, CmdCanvasSet: true, CmdUserUpsert: true,
}

// apply sends cmd to m. For a member of a threeNodes group and an idempotent command it goes to whichever member
// leads, again on the next one if the leader changes meanwhile: the test's Raft timeouts are short, so on a busy
// machine leadership can move, and what these tests check does not depend on which node leads.
func apply(t *testing.T, m *member, cmd Command) error {
	t.Helper()
	if len(m.peers) == 0 || !idempotentCommands[cmd.Type] {
		return m.node.Apply(cmd, 5*time.Second)
	}
	// Only a leader change is tried again; any other error, including a refusal the test expects, is returned.
	deadline := time.Now().Add(30 * time.Second)
	var err error = ErrNotLeader{}
	for time.Now().Before(deadline) {
		for _, p := range m.peers {
			if !p.node.IsLeader() {
				continue
			}
			if err = p.node.Apply(cmd, 5*time.Second); err == nil || !leaderChanged(err) {
				return err
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func mustApply(t *testing.T, m *member, cmd Command) {
	t.Helper()
	require.NoError(t, apply(t, m, cmd))
}

func (m *member) cluster(name string) (models.Cluster, bool) {
	var c models.Cluster
	if err := m.db.DB().Where("name = ?", name).First(&c).Error; err != nil {
		return c, false
	}
	return c, true
}

var mac4, mac5 = "aa:00:00:00:00:04", "aa:00:00:00:00:05"

// Local IDs differ between nodes: b already holds a node of its own, so the
// fleet's nodes get different IDs there. References must still line up.
func skewIDs(t *testing.T, b *member) {
	t.Helper()
	require.NoError(t, b.db.DB().Create(&models.Node{Name: "local-only", IPAddress: "10.9.9.9", MACAddress: "zz:zz"}).Error)
}

func TestClustersAndMembershipSurviveDifferentLocalIDs(t *testing.T) {
	a, b, c := threeNodes(t, 18300)
	skewIDs(t, b)

	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")})
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-05", mac5, "10.0.0.5")})
	mustApply(t, a, Command{Type: CmdClusterUpsert, Cluster: &ClusterRecord{
		Name: "lab", HA: true, NodeToken: "k3s-secret", MasterEndpoint: "https://10.0.0.4:6443",
		PlannedNodes: []PlannedRef{{MAC: mac5, Role: models.NodeRoleWorker}},
	}})
	mustApply(t, a, Command{Type: CmdNodeAssign, Membership: &Membership{MAC: mac4, Cluster: "lab", Role: models.NodeRoleMaster, NodeName: "pi-04", KubeVersion: "v1.31"}})

	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			n, ok := m.nodeByMAC(mac4)
			return ok && n.ClusterID != nil && n.Role == models.NodeRoleMaster && n.KubeVersion == "v1.31"
		}, 5*time.Second, 50*time.Millisecond, m.id)

		cl, ok := m.cluster("lab")
		require.True(t, ok, m.id)
		assert.True(t, cl.HA)
		assert.Equal(t, "k3s-secret", cl.NodeToken)
		n4, _ := m.nodeByMAC(mac4)
		n5, _ := m.nodeByMAC(mac5)
		assert.Equal(t, cl.ID, *n4.ClusterID, "%s: membership points at this node's own cluster ID", m.id)
		require.Len(t, cl.PlannedNodes, 1)
		assert.Equal(t, n5.ID, cl.PlannedNodes[0].NodeID, "%s: planned node resolves to this node's own ID", m.id)
	}

	// Deleting the cluster takes everyone out of it, everywhere.
	mustApply(t, a, Command{Type: CmdClusterDelete, Key: "lab"})
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			_, has := m.cluster("lab")
			n, _ := m.nodeByMAC(mac4)
			return !has && n.ClusterID == nil
		}, 5*time.Second, 50*time.Millisecond, m.id)
	}
	// Deleting it again is harmless.
	mustApply(t, a, Command{Type: CmdClusterDelete, Key: "lab"})
}

func TestClusterCommandsRejectUnknownReferences(t *testing.T) {
	a := newMember(t, "pi-03", addr(18310), true)
	waitLeader(t, a)
	assert.Error(t, apply(t, a, Command{Type: CmdClusterUpsert, Cluster: &ClusterRecord{Name: "x", PlannedNodes: []PlannedRef{{MAC: "nope"}}}}))
	assert.Error(t, apply(t, a, Command{Type: CmdNodeAssign, Membership: &Membership{MAC: "nope", Cluster: "x"}}))
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")})
	assert.Error(t, apply(t, a, Command{Type: CmdNodeAssign, Membership: &Membership{MAC: mac4, Cluster: "missing"}}))
	assert.Error(t, apply(t, a, Command{Type: CmdClusterUpsert}))
	assert.Error(t, apply(t, a, Command{Type: CmdClusterDelete}))
}

func TestAJoinTokenCanBeUsedOnlyOnce(t *testing.T) {
	a, b, c := threeNodes(t, 18320)
	now := time.Now()
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")})
	mustApply(t, a, Command{Type: CmdTokenCreate, Token: &TokenRecord{Hash: "h1", Description: "pi-04", ExpiresAt: now.Add(time.Hour)}})
	// Creating the same token twice is harmless.
	mustApply(t, a, Command{Type: CmdTokenCreate, Token: &TokenRecord{Hash: "h1", ExpiresAt: now.Add(time.Hour)}})

	mustApply(t, a, Command{Type: CmdTokenUse, Key: "h1", Now: now, Token: &TokenRecord{NodeMAC: mac4}})
	// The second use loses, whichever node asks, because the log has one order.
	assert.ErrorIs(t, apply(t, a, Command{Type: CmdTokenUse, Key: "h1", Now: now}), ErrTokenUnavailable)

	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			var tok models.JoinToken
			return m.db.DB().Where("token_hash = ?", "h1").First(&tok).Error == nil && tok.UsedAt != nil && tok.NodeID != nil
		}, 5*time.Second, 50*time.Millisecond, m.id)
	}
}

func TestExpiredAndUnknownTokensAreRefused(t *testing.T) {
	a := newMember(t, "pi-03", addr(18330), true)
	waitLeader(t, a)
	now := time.Now()
	mustApply(t, a, Command{Type: CmdTokenCreate, Token: &TokenRecord{Hash: "old", ExpiresAt: now.Add(-time.Minute)}})
	assert.ErrorIs(t, apply(t, a, Command{Type: CmdTokenUse, Key: "old", Now: now}), ErrTokenUnavailable)
	assert.ErrorIs(t, apply(t, a, Command{Type: CmdTokenUse, Key: "missing", Now: now}), ErrTokenUnavailable)
	assert.Error(t, apply(t, a, Command{Type: CmdTokenUse, Key: "old"}), "the time must come from the proposer")
	assert.Error(t, apply(t, a, Command{Type: CmdTokenCreate}))
}

func TestJoinRequestsGoThroughApprovalOnEveryNode(t *testing.T) {
	a, b, _ := threeNodes(t, 18340)
	now := time.Now()
	req := RequestRecord{PollHash: "p1", Code: "AB12", Name: "pi-06", IPAddress: "10.0.0.6", MACAddress: "aa:00:00:00:00:06", RemoteAddr: "10.0.0.6:5000", ExpiresAt: now.Add(10 * time.Minute)}
	mustApply(t, a, Command{Type: CmdRequestCreate, Request: &req})

	// A retry from the same machine replaces the open request.
	retry := req
	retry.PollHash = "p2"
	mustApply(t, a, Command{Type: CmdRequestCreate, Request: &retry})
	require.Eventually(t, func() bool {
		var n int64
		b.db.DB().Model(&models.JoinRequest{}).Count(&n)
		return n == 1
	}, 5*time.Second, 50*time.Millisecond)

	mustApply(t, a, Command{Type: CmdRequestApprove, Request: &RequestRecord{PollHash: "p2", AgentToken: "agent-secret"}})
	// It cannot be approved or denied twice.
	assert.ErrorIs(t, apply(t, a, Command{Type: CmdRequestApprove, Request: &RequestRecord{PollHash: "p2", AgentToken: "other"}}), ErrRequestNotPending)
	assert.ErrorIs(t, apply(t, a, Command{Type: CmdRequestDeny, Key: "p2"}), ErrRequestNotPending)

	require.Eventually(t, func() bool {
		var jr models.JoinRequest
		return b.db.DB().Where("poll_hash = ?", "p2").First(&jr).Error == nil && jr.Status == models.JoinRequestApproved && jr.AgentToken == "agent-secret"
	}, 5*time.Second, 50*time.Millisecond)

	// Collecting the token clears it everywhere.
	mustApply(t, a, Command{Type: CmdRequestDeliver, Key: "p2"})
	require.Eventually(t, func() bool {
		var jr models.JoinRequest
		return b.db.DB().Where("poll_hash = ?", "p2").First(&jr).Error == nil && jr.Delivered && jr.AgentToken == ""
	}, 5*time.Second, 50*time.Millisecond)

	// Old requests are purged against the proposer's clock.
	mustApply(t, a, Command{Type: CmdRequestPurge, Now: now.Add(48 * time.Hour)})
	require.Eventually(t, func() bool {
		var n int64
		b.db.DB().Model(&models.JoinRequest{}).Count(&n)
		return n == 0
	}, 5*time.Second, 50*time.Millisecond)
}

func TestDenyingARequest(t *testing.T) {
	a := newMember(t, "pi-03", addr(18350), true)
	waitLeader(t, a)
	mustApply(t, a, Command{Type: CmdRequestCreate, Request: &RequestRecord{PollHash: "p1", MACAddress: mac4, ExpiresAt: time.Now().Add(time.Hour)}})
	mustApply(t, a, Command{Type: CmdRequestDeny, Key: "p1"})
	var jr models.JoinRequest
	require.NoError(t, a.db.DB().Where("poll_hash = ?", "p1").First(&jr).Error)
	assert.Equal(t, models.JoinRequestDenied, jr.Status)
	assert.Error(t, apply(t, a, Command{Type: CmdRequestDeny}))
	assert.Error(t, apply(t, a, Command{Type: CmdRequestCreate}))
}

func TestAccountsWorkOnEveryNode(t *testing.T) {
	a, b, c := threeNodes(t, 18360)
	mustApply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "spencer", PasswordHash: "$2a$hash", Role: "admin"}})
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			var u models.User
			return m.db.DB().Where("username = ?", "spencer").First(&u).Error == nil && u.Role == "admin" && u.PasswordHash == "$2a$hash"
		}, 5*time.Second, 50*time.Millisecond, m.id)
	}

	// The only admin cannot be disabled; with a second admin it can.
	assert.Error(t, apply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "spencer", PasswordHash: "$2a$new", Role: "admin", Disabled: true}}))
	mustApply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "backup", PasswordHash: "$2a$b", Role: "admin"}})
	mustApply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "spencer", PasswordHash: "$2a$new", Role: "admin", Disabled: true}})
	require.Eventually(t, func() bool {
		var u models.User
		return c.db.DB().Where("username = ?", "spencer").First(&u).Error == nil && u.Disabled && u.PasswordHash == "$2a$new"
	}, 5*time.Second, 50*time.Millisecond)

	mustApply(t, a, Command{Type: CmdUserDelete, Key: "spencer"})
	// And the account can be created again afterwards.
	mustApply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "spencer", PasswordHash: "$2a$again", Role: "viewer"}})
	assert.Error(t, apply(t, a, Command{Type: CmdUserUpsert, User: &UserRecord{Username: "x"}}))
	assert.Error(t, apply(t, a, Command{Type: CmdUserDelete}))
}

func TestSnapshotCarriesEverythingAndFixesReferences(t *testing.T) {
	a := newMember(t, "pi-03", addr(18370), true)
	b := newMember(t, "pi-04", addr(18371), true)
	skewIDs(t, b)
	now := time.Now()

	for _, cmd := range []Command{
		{Type: CmdSetSetting, Key: "k", Value: "v"},
		{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")},
		{Type: CmdNodeUpsert, Node: pi("pi-05", mac5, "10.0.0.5")},
		{Type: CmdClusterUpsert, Cluster: &ClusterRecord{Name: "lab", PlannedNodes: []PlannedRef{{MAC: mac5, Role: models.NodeRoleWorker}}}},
		{Type: CmdNodeAssign, Membership: &Membership{MAC: mac4, Cluster: "lab", Role: models.NodeRoleMaster}},
		{Type: CmdTokenCreate, Token: &TokenRecord{Hash: "t1", ExpiresAt: now.Add(time.Hour)}},
		{Type: CmdTokenCreate, Token: &TokenRecord{Hash: "t2", ExpiresAt: now.Add(time.Hour)}},
		{Type: CmdTokenUse, Key: "t2", Now: now, Token: &TokenRecord{NodeMAC: mac4}},
		{Type: CmdRequestCreate, Request: &RequestRecord{PollHash: "p1", Name: "pi-06", MACAddress: "aa:06", ExpiresAt: now.Add(time.Hour)}},
		{Type: CmdRequestApprove, Request: &RequestRecord{PollHash: "p1", AgentToken: "secret", NodeMAC: mac5}},
		{Type: CmdUserUpsert, User: &UserRecord{Username: "spencer", PasswordHash: "h", Role: "admin"}},
	} {
		require.NoError(t, a.store.Apply(cmd), cmd.Type)
	}
	snap, err := a.store.Snapshot()
	require.NoError(t, err)

	// b holds stale records of its own that the snapshot replaces.
	require.NoError(t, b.store.Apply(Command{Type: CmdUserUpsert, User: &UserRecord{Username: "stale", PasswordHash: "h", Role: "viewer"}}))
	require.NoError(t, b.store.Apply(Command{Type: CmdClusterUpsert, Cluster: &ClusterRecord{Name: "stale"}}))
	require.NoError(t, b.store.Restore(snap))

	_, stale := b.cluster("stale")
	assert.False(t, stale)
	var staleUser int64
	b.db.DB().Model(&models.User{}).Where("username = ?", "stale").Count(&staleUser)
	assert.Zero(t, staleUser)

	cl, ok := b.cluster("lab")
	require.True(t, ok)
	n4, _ := b.nodeByMAC(mac4)
	n5, _ := b.nodeByMAC(mac5)
	require.NotNil(t, n4.ClusterID)
	assert.Equal(t, cl.ID, *n4.ClusterID)
	assert.Equal(t, models.NodeRoleMaster, n4.Role)
	require.Len(t, cl.PlannedNodes, 1)
	assert.Equal(t, n5.ID, cl.PlannedNodes[0].NodeID)

	var used models.JoinToken
	require.NoError(t, b.db.DB().Where("token_hash = ?", "t2").First(&used).Error)
	require.NotNil(t, used.UsedAt)
	require.NotNil(t, used.NodeID)
	assert.Equal(t, n4.ID, *used.NodeID, "the token's node is this node's own ID for that MAC")
	var jr models.JoinRequest
	require.NoError(t, b.db.DB().Where("poll_hash = ?", "p1").First(&jr).Error)
	require.NotNil(t, jr.NodeID)
	assert.Equal(t, n5.ID, *jr.NodeID)
	v, _ := b.setting("k")
	assert.Equal(t, "v", v)
}

func TestAnUnknownCommandIsRefused(t *testing.T) {
	a := newMember(t, "pi-03", addr(18380), true)
	waitLeader(t, a)
	assert.Error(t, apply(t, a, Command{Type: "nonsense.thing"}))
}

func TestTheCanvasReachesEveryNodeWithLocalNodeLinks(t *testing.T) {
	a, b, c := threeNodes(t, 18330)
	skewIDs(t, b)
	mustApply(t, a, Command{Type: CmdNodeUpsert, Node: pi("pi-04", mac4, "10.0.0.4")})

	mustApply(t, a, Command{Type: CmdCanvasSet, Canvas: []ObjectRecord{
		{ID: 1, Kind: models.NetObjVLAN, Name: "iot", Proposed: true},
		{ID: 2, Kind: models.NetObjService, Name: "dns", ParentID: ptrUint(1), Links: []string{"node:mac:" + mac4, "obj:1", "node:mac:unknown"}},
	}})

	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool {
			var objs []models.NetworkObject
			if err := m.db.DB().Order("id").Find(&objs).Error; err != nil || len(objs) != 2 {
				return false
			}
			n, ok := m.nodeByMAC(mac4)
			return ok && len(objs[1].Links) == 2 && objs[1].Links[0] == "node:"+strconv.Itoa(int(n.ID)) && objs[1].Links[1] == "obj:1"
		}, 5*time.Second, 50*time.Millisecond, m.id)
	}

	// A later canvas replaces the earlier one.
	mustApply(t, a, Command{Type: CmdCanvasSet, Canvas: nil})
	require.Eventually(t, func() bool {
		var n int64
		c.db.DB().Model(&models.NetworkObject{}).Count(&n)
		return n == 0
	}, 5*time.Second, 50*time.Millisecond)
}

func ptrUint(v uint) *uint { return &v }

// Approving a request stores the node and approves the request in one step.
// Neither half may happen without the other.
func TestApprovingStoresTheNodeAndApprovesTheRequestTogether(t *testing.T) {
	m := newMember(t, "solo", "127.0.0.1:18970", true)
	waitLeader(t, m)
	apply := func(c Command) error { return m.node.Apply(c, 5*time.Second) }
	node := func(mac string) *NodeIdentity {
		return &NodeIdentity{Name: "pi-" + mac, MACAddress: mac, IPAddress: "10.0.0.9", AgentToken: "tok", Guard: true}
	}
	request := func(poll, mac string) {
		require.NoError(t, apply(Command{Type: CmdRequestCreate, Request: &RequestRecord{
			PollHash: poll, MACAddress: mac, Name: "pi-" + mac, ExpiresAt: time.Now().Add(time.Hour), RemoteAddr: "203.0.113.1"}}))
	}
	nodes := func(mac string) int64 {
		var n int64
		require.NoError(t, m.db.DB().Model(&models.Node{}).Where("mac_address = ?", mac).Count(&n).Error)
		return n
	}

	// denied in the meantime: nothing is stored
	request("poll-denied", "aa:00:00:00:00:01")
	require.NoError(t, apply(Command{Type: CmdRequestDeny, Key: "poll-denied"}))
	err := apply(Command{Type: CmdRequestApprove, Node: node("aa:00:00:00:00:01"), Request: &RequestRecord{PollHash: "poll-denied", AgentToken: "tok"}})
	assert.ErrorContains(t, err, ErrRequestNotPending.Error())
	assert.Zero(t, nodes("aa:00:00:00:00:01"), "a denied machine does not become a node")

	// a known machine that has no permission to be replaced: the request stays waiting
	require.NoError(t, apply(Command{Type: CmdNodeUpsert, Node: &NodeIdentity{Name: "real", MACAddress: "aa:00:00:00:00:02", IPAddress: "10.0.0.2", AgentToken: "real-token"}}))
	request("poll-known", "aa:00:00:00:00:02")
	err = apply(Command{Type: CmdRequestApprove, Node: node("aa:00:00:00:00:02"), Request: &RequestRecord{PollHash: "poll-known", AgentToken: "tok"}})
	assert.ErrorContains(t, err, ErrKnownNode.Error())
	var real models.Node
	require.NoError(t, m.db.DB().Where("mac_address = ?", "aa:00:00:00:00:02").First(&real).Error)
	assert.Equal(t, "real-token", real.AgentToken, "the real node's token was not rotated away")
	var jr models.JoinRequest
	require.NoError(t, m.db.DB().Where("poll_hash = ?", "poll-known").First(&jr).Error)
	assert.Equal(t, models.JoinRequestPending, jr.Status)

	// the normal case does both
	request("poll-ok", "aa:00:00:00:00:03")
	require.NoError(t, apply(Command{Type: CmdRequestApprove, Node: node("aa:00:00:00:00:03"), Request: &RequestRecord{PollHash: "poll-ok", AgentToken: "tok"}}))
	assert.EqualValues(t, 1, nodes("aa:00:00:00:00:03"))
	var approved models.JoinRequest
	require.NoError(t, m.db.DB().Where("poll_hash = ?", "poll-ok").First(&approved).Error)
	assert.Equal(t, models.JoinRequestApproved, approved.Status)
	require.NotNil(t, approved.NodeID)
}
