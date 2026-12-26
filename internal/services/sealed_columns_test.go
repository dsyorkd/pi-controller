package services

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/sealed/sealedtest"
)

// sealingOn turns sealing on with a fresh key for the test and off again afterwards.
func sealingOn(t *testing.T) *SecretBox {
	t.Helper()
	key := []byte(strings.Repeat("k", 32))
	box, err := NewSecretBoxFromKey(key)
	require.NoError(t, err)
	prev := sealed.Swap(box)
	t.Cleanup(func() { sealed.Use(prev) })
	return box
}

// updateClusterForTest sets cluster columns the way production code does, sealing the secret ones for the row.
func updateClusterForTest(t *testing.T, db *gorm.DB, c *models.Cluster, cols map[string]interface{}) {
	t.Helper()
	require.NoError(t, models.SealColumns("clusters", c.ID, cols, "node_token", "kube_config"))
	require.NoError(t, db.Model(c).Updates(cols).Error)
}

// rawColumn reads a column as the database holds it, around every model hook.
func rawColumn(t *testing.T, db *gorm.DB, table, column string, id uint) string {
	t.Helper()
	var v string
	require.NoError(t, db.Raw("SELECT "+column+" FROM "+table+" WHERE id = ?", id).Scan(&v).Error)
	return v
}

func TestAgentTokenIsSealedInTheDatabaseOnEveryWritePath(t *testing.T) {
	f := newK3sFixture(t)
	sealingOn(t)
	db := f.db.DB()

	n := &models.Node{Name: "a", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:0a", AgentToken: "token-for-a"}
	require.NoError(t, db.Create(n).Error)
	assert.Equal(t, "token-for-a", n.AgentToken, "the model keeps the plain value after the write")
	raw := rawColumn(t, db, "nodes", "agent_token", n.ID)
	assert.True(t, sealed.IsSealed(raw), "create stores sealed text, got %q", raw)
	assert.NotContains(t, raw, "token-for-a")

	var got models.Node
	require.NoError(t, db.First(&got, n.ID).Error)
	assert.Equal(t, "token-for-a", got.AgentToken)

	// A save of a node read earlier seals again; an omitted column is left alone.
	got.AgentToken = "token-two"
	require.NoError(t, db.Save(&got).Error)
	assert.True(t, sealed.IsSealed(rawColumn(t, db, "nodes", "agent_token", n.ID)))
	var again models.Node
	require.NoError(t, db.First(&again, n.ID).Error)
	assert.Equal(t, "token-two", again.AgentToken)
	again.Name = "renamed"
	require.NoError(t, db.Omit("agent_token").Save(&again).Error)
	var after models.Node
	require.NoError(t, db.First(&after, n.ID).Error)
	assert.Equal(t, "token-two", after.AgentToken)

	// A write that carries a plain secret around the hooks is refused, so no path can leave plain text behind.
	err := db.Model(&models.Node{}).Where("id = ?", n.ID).Updates(map[string]interface{}{"agent_token": "plain"}).Error
	require.Error(t, err)
	assert.True(t, sealed.IsSealed(rawColumn(t, db, "nodes", "agent_token", n.ID)))
	err = db.Model(&models.Node{}).Where("id = ?", n.ID).Updates(models.Node{AgentToken: "plain"}).Error
	require.Error(t, err)

	// The watcher's query on "has a token" still works with sealed values.
	var withToken []models.Node
	require.NoError(t, db.Where("agent_token <> ''").Find(&withToken).Error)
	require.Len(t, withToken, 1)
	assert.Equal(t, "token-two", withToken[0].AgentToken)
}

func TestClusterSecretsAreSealedWhenWrittenByMap(t *testing.T) {
	f := newK3sFixture(t)
	sealingOn(t)
	db := f.db.DB()

	require.NoError(t, f.k3s.updateCluster(f.cluster.ID, map[string]interface{}{"node_token": "join-token", "kube_config": "a3ViZQ==", "status_message": "ok"}))
	for _, col := range []string{"node_token", "kube_config"} {
		assert.True(t, sealed.IsSealed(rawColumn(t, db, "clusters", col, f.cluster.ID)), col)
	}
	var c models.Cluster
	require.NoError(t, db.First(&c, f.cluster.ID).Error)
	assert.Equal(t, "join-token", c.NodeToken)
	assert.Equal(t, "a3ViZQ==", c.KubeConfig)

	// Created with the values already set (struct path).
	c2 := &models.Cluster{Name: "second", NodeToken: "tok2", KubeConfig: "a2U="}
	require.NoError(t, db.Create(c2).Error)
	assert.True(t, sealed.IsSealed(rawColumn(t, db, "clusters", "node_token", c2.ID)))
	assert.Equal(t, "tok2", c2.NodeToken)
}

func TestAJoinRequestKeepsItsHeldTokenSealed(t *testing.T) {
	f := newK3sFixture(t)
	sealingOn(t)
	db := f.db.DB()
	jr := &models.JoinRequest{PollHash: "ph", Name: "n", MACAddress: "02:00:00:00:00:0b", Status: models.JoinRequestPending}
	require.NoError(t, db.Create(jr).Error)

	cols := map[string]interface{}{"status": models.JoinRequestApproved, "agent_token": "held-token"}
	require.NoError(t, models.SealColumns("join_requests", jr.ID, cols, "agent_token"))
	require.NoError(t, db.Model(&models.JoinRequest{}).Where("id = ?", jr.ID).Updates(cols).Error)
	assert.True(t, sealed.IsSealed(rawColumn(t, db, "join_requests", "agent_token", jr.ID)))
	var got models.JoinRequest
	require.NoError(t, db.First(&got, jr.ID).Error)
	assert.Equal(t, "held-token", got.AgentToken)

	// Delivery clears it with an empty value, which needs no sealing.
	require.NoError(t, db.Model(&models.JoinRequest{}).Where("id = ?", jr.ID).Updates(map[string]interface{}{"delivered": true, "agent_token": ""}).Error)
	assert.Empty(t, rawColumn(t, db, "join_requests", "agent_token", jr.ID))
}

func TestASealedValueThatCannotBeOpenedIsAnErrorNeverEmpty(t *testing.T) {
	f := newK3sFixture(t)
	sealingOn(t)
	db := f.db.DB()
	a := &models.Node{Name: "a", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:0a", AgentToken: "token-a"}
	b := &models.Node{Name: "b", IPAddress: "10.0.0.2", MACAddress: "02:00:00:00:00:0b", AgentToken: "token-b"}
	require.NoError(t, db.Create(a).Error)
	require.NoError(t, db.Create(b).Error)

	// A sealed value copied into another row does not open there.
	require.NoError(t, db.Exec("UPDATE nodes SET agent_token = (SELECT agent_token FROM nodes WHERE id = ?) WHERE id = ?", a.ID, b.ID).Error)
	var moved models.Node
	err := db.First(&moved, b.ID).Error
	require.Error(t, err, "a value sealed for another row must not read as a token")
	assert.Empty(t, moved.AgentToken)

	// With the key gone, a sealed value is an error too.
	sealed.Use(nil)
	var lost models.Node
	require.ErrorIs(t, db.First(&lost, a.ID).Error, sealed.ErrNoKey)
	assert.Empty(t, lost.AgentToken)

	// Another key does not open it either.
	other, err := NewSecretBoxFromKey([]byte(strings.Repeat("z", 32)))
	require.NoError(t, err)
	sealed.Use(other)
	require.Error(t, db.First(&lost, a.ID).Error)
}

func TestPlaintextFromBeforeSealingStillReadsAndIsSealedOnTheNextSave(t *testing.T) {
	f := newK3sFixture(t)
	db := f.db.DB()
	sealedtest.Set(t, nil, nil) // sealing off for the first write, whatever the test run's mode
	n := &models.Node{Name: "old", IPAddress: "10.0.0.9", MACAddress: "02:00:00:00:00:09", AgentToken: "old-token"}
	require.NoError(t, db.Create(n).Error) // sealing is off: stored as it is
	assert.Equal(t, "old-token", rawColumn(t, db, "nodes", "agent_token", n.ID))

	sealingOn(t)
	var got models.Node
	require.NoError(t, db.First(&got, n.ID).Error)
	assert.Equal(t, "old-token", got.AgentToken)
	require.NoError(t, db.Save(&got).Error)
	assert.True(t, sealed.IsSealed(rawColumn(t, db, "nodes", "agent_token", n.ID)))
}

func TestOneUnreadableValueDoesNotTakeTheListDown(t *testing.T) {
	f := newK3sFixture(t)
	sealingOn(t)
	db := f.db.DB()
	a := &models.Node{Name: "a", IPAddress: "10.0.0.1", MACAddress: "02:00:00:00:00:0a", AgentToken: "token-a"}
	b := &models.Node{Name: "b", IPAddress: "10.0.0.2", MACAddress: "02:00:00:00:00:0b", AgentToken: "token-b"}
	require.NoError(t, db.Create(a).Error)
	require.NoError(t, db.Create(b).Error)
	require.NoError(t, db.Exec("UPDATE nodes SET agent_token = (SELECT agent_token FROM nodes WHERE id = ?) WHERE id = ?", a.ID, b.ID).Error)
	damaged := rawColumn(t, f.db.DB(), "nodes", "agent_token", b.ID)

	var nodes []models.Node
	require.NoError(t, db.Order("id").Find(&nodes).Error, "the list still reads")
	require.Len(t, nodes, 2)
	assert.Equal(t, "token-a", nodes[0].AgentToken)
	assert.False(t, nodes[0].SecretUnreadable)
	assert.Empty(t, nodes[1].AgentToken)
	assert.True(t, nodes[1].SecretUnreadable, "the damaged row is flagged, not blank without a sign")

	// Saving the flagged row (a rename) does not blank the stored value.
	nodes[1].Name = "renamed"
	require.NoError(t, db.Save(&nodes[1]).Error)
	assert.Equal(t, damaged, rawColumn(t, db, "nodes", "agent_token", b.ID))

	// The same for clusters.
	c1 := &models.Cluster{Name: "c1", NodeToken: "t1", KubeConfig: "k1"}
	c2 := &models.Cluster{Name: "c2", NodeToken: "t2", KubeConfig: "k2"}
	require.NoError(t, db.Create(c1).Error)
	require.NoError(t, db.Create(c2).Error)
	require.NoError(t, db.Exec("UPDATE clusters SET node_token = (SELECT node_token FROM clusters WHERE id = ?) WHERE id = ?", c1.ID, c2.ID).Error)
	var clusters []models.Cluster
	require.NoError(t, db.Order("id").Find(&clusters).Error)
	byName := map[string]models.Cluster{}
	for _, c := range clusters {
		byName[c.Name] = c
	}
	assert.False(t, byName["c1"].SecretUnreadable)
	assert.True(t, byName["c2"].SecretUnreadable)
	assert.Equal(t, "k2", byName["c2"].KubeConfig, "a value that opens still reads")
}

func TestSealedTablesKeepTheirRowID(t *testing.T) {
	f := newK3sFixture(t)
	for _, table := range []string{"nodes", "clusters", "join_requests"} {
		var pk string
		require.NoError(t, f.db.DB().Raw("SELECT type FROM pragma_table_info(?) WHERE name = 'id' AND pk = 1", table).Scan(&pk).Error)
		assert.Equal(t, "integer", strings.ToLower(pk), "%s: id must be the table's own row id", table)
	}
}
