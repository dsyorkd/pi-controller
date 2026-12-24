package services

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func auditFixture(t *testing.T) (*NodeSystemService, *models.Node, *lifeFixture) {
	t.Helper()
	f := newLifeFixture(t)
	s := NewNodeSystemService(f.db, nil)
	s.SetReplicator(raftOn(t, f.db))
	return s, f.worker, f
}

func TestAFinishedActionIsSharedAndSeenFromAnotherServingNode(t *testing.T) {
	s, node, f := auditFixture(t)
	rec := &models.NodeAction{Actor: "spencer", NodeID: node.ID, NodeName: node.Name, Area: "services", Action: "restart", Target: "ssh", Result: models.NodeActionOK}
	require.NoError(t, f.db.DB().Create(rec).Error)
	s.shareActionsOnce(time.Now())

	// On another serving node the local record does not exist, only the shared one.
	require.NoError(t, f.db.DB().Delete(rec).Error)
	got, err := s.Actions(node.ID, 50)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "ssh", got[0].Target)
	assert.Equal(t, "spencer", got[0].Actor)
	assert.NotZero(t, got[0].ID)
}

func TestARecordKnownLocallyAndSharedIsListedOnce(t *testing.T) {
	s, node, f := auditFixture(t)
	require.NoError(t, f.db.DB().Create(&models.NodeAction{Actor: "spencer", NodeID: node.ID, NodeName: node.Name, Area: "services", Action: "stop", Target: "cron", Result: models.NodeActionFailed}).Error)
	s.shareActionsOnce(time.Now())
	got, err := s.Actions(node.ID, 50)
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

// An attempt that has not finished is only on the node that made it.
func TestAnUnfinishedActionIsNotShared(t *testing.T) {
	s, node, f := auditFixture(t)
	require.NoError(t, f.db.DB().Create(&models.NodeAction{Actor: "spencer", NodeID: node.ID, Area: "packages", Action: "install", Target: "vim", Result: models.NodeActionStarted}).Error)
	s.shareActionsOnce(time.Now())
	var n int64
	f.db.DB().Model(&models.Setting{}).Where("key LIKE ?", auditPrefix+"%").Count(&n)
	assert.Zero(t, n)
}

func TestAnActionThatSettlesLaterIsSharedWithItsResult(t *testing.T) {
	s, node, f := auditFixture(t)
	rec := &models.NodeAction{Actor: "spencer", NodeID: node.ID, Area: "packages", Action: "install", Target: "vim", Result: models.NodeActionStarted}
	require.NoError(t, f.db.DB().Create(rec).Error)
	s.shareActionsOnce(time.Now())
	require.NoError(t, f.db.DB().Model(rec).Update("result", models.NodeActionOK).Error)
	s.shareActionsOnce(time.Now())
	require.NoError(t, f.db.DB().Delete(rec).Error)
	got, err := s.Actions(node.ID, 50)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, models.NodeActionOK, got[0].Result)
}

func TestSharedRecordsOlderThanTheRetentionAreRemoved(t *testing.T) {
	s, node, f := auditFixture(t)
	old := time.Now().Add(-auditKeep - time.Hour)
	require.NoError(t, putSetting(f.db.DB(), s.repl, auditKey(node.MACAddress, old, "spencer"), `{"actor":"spencer"}`))
	s.shareActionsOnce(time.Now())
	_, ok := settingValue(t, f.db, auditKey(node.MACAddress, old, "spencer"))
	assert.False(t, ok)
}

func TestWithoutReplicationNothingIsShared(t *testing.T) {
	f := newLifeFixture(t)
	s := NewNodeSystemService(f.db, nil)
	require.NoError(t, f.db.DB().Create(&models.NodeAction{Actor: "spencer", NodeID: f.worker.ID, Area: "services", Action: "stop", Target: "x", Result: models.NodeActionOK}).Error)
	s.shareActionsOnce(time.Now())
	var n int64
	f.db.DB().Model(&models.Setting{}).Where("key LIKE ?", auditPrefix+"%").Count(&n)
	assert.Zero(t, n)
}

func TestTheCleanUpScanRunsHourlyAndOnlyOnTheLeader(t *testing.T) {
	s, node, f := auditFixture(t)
	leads := false
	s.SetGate(func() bool { return leads })
	old := time.Now().Add(-auditKeep - time.Hour)
	key := auditKey(node.MACAddress, old, "spencer")
	require.NoError(t, putSetting(f.db.DB(), s.repl, key, `{"actor":"spencer"}`))
	now := time.Now()
	s.shareActionsOnce(now)
	_, ok := settingValue(t, f.db, key)
	assert.True(t, ok, "a follower leaves the records to the leader")
	leads = true
	s.shareActionsOnce(now)
	_, ok = settingValue(t, f.db, key)
	assert.False(t, ok, "the leader removes them")
	require.NoError(t, putSetting(f.db.DB(), s.repl, key, `{"actor":"spencer"}`))
	s.shareActionsOnce(now.Add(time.Minute))
	_, ok = settingValue(t, f.db, key)
	assert.True(t, ok, "and does not scan again within the hour")
	s.shareActionsOnce(now.Add(auditPurgeEvery + time.Minute))
	_, ok = settingValue(t, f.db, key)
	assert.False(t, ok)
}
