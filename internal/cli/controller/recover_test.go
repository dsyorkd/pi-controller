package controller

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestRecoverMakesTheSurvivingNodeAFleetOfOne(t *testing.T) {
	log := logger.Default()
	db := testDB(t)
	cfg := replConfig(t, "pi-03", 18910, true)
	node, err := startReplication(cfg, db, log)
	require.NoError(t, err)
	require.NoError(t, node.Apply(replicated.Command{Type: replicated.CmdSetSetting, Key: "kept", Value: "yes"}, 10*time.Second))
	require.NoError(t, node.Close()) // the controller is stopped

	backup, err := recoverFleet(cfg, db, time.Now())
	require.NoError(t, err)
	_, err = os.Stat(backup)
	require.NoError(t, err, "the database was backed up first")

	// the controller starts again, in the same group of one
	node, err = startReplication(cfg, db, log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	require.NoError(t, node.WaitLeader(10*time.Second))
	var s models.Setting
	require.NoError(t, db.DB().Where("key = ?", "kept").First(&s).Error)
	assert.Equal(t, "yes", s.Value)
	require.NoError(t, node.Apply(replicated.Command{Type: replicated.CmdSetSetting, Key: "after", Value: "recovery"}, 10*time.Second))
	require.Eventually(t, node.CaughtUp, 10*time.Second, 50*time.Millisecond, "the readiness check lets the user in")
}

func TestRecoverRefusesWhenThereIsNothingToRecover(t *testing.T) {
	db := testDB(t)
	off := replConfig(t, "pi-03", 18911, true)
	off.Fleet.Replication.Enabled = false
	_, err := recoverFleet(off, db, time.Now())
	assert.ErrorContains(t, err, "not enabled")

	never := replConfig(t, "pi-03", 18912, true)
	_, err = recoverFleet(never, db, time.Now())
	assert.ErrorContains(t, err, "never been part of a fleet")
	_, statErr := os.Stat(filepath.Join(never.App.DataDir, "backups"))
	assert.True(t, os.IsNotExist(statErr), "and it changed nothing")
}

func TestRecoverCommandNeedsConfirmation(t *testing.T) {
	cmd := NewRecoverCommand()
	cmd.SetArgs(nil)
	err := cmd.Execute()
	assert.ErrorContains(t, err, "--yes")
}
