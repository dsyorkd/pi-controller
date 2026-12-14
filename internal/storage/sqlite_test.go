package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// Run with CGO_ENABLED=0 in CI, the way release binaries are built.
func TestNewOpensAndReopensDatabase(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")

	db, err := New(cfg, logger.Default())
	require.NoError(t, err)

	node := models.Node{Name: "n1", IPAddress: "192.0.2.1", LastSeen: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	require.NoError(t, db.DB().Create(&node).Error)
	require.NoError(t, db.Close())

	db, err = New(cfg, logger.Default())
	require.NoError(t, err)
	defer db.Close()

	var got models.Node
	require.NoError(t, db.DB().First(&got, node.ID).Error)
	assert.True(t, node.LastSeen.Equal(got.LastSeen))

	var stored string
	require.NoError(t, db.DB().Raw("SELECT CAST(last_seen AS TEXT) FROM nodes").Scan(&stored).Error)
	assert.Equal(t, "2026-01-02 03:04:05+00:00", stored)
}
