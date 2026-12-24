package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestGPIOReadingCanBeStored(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")

	db, err := New(cfg, logger.Default())
	require.NoError(t, err)
	defer db.Close()

	// Foreign keys are on, so the reading needs a real device on a real node.
	node := models.Node{Name: "n", IPAddress: "192.0.2.1", MACAddress: "02:00:00:00:00:01"}
	require.NoError(t, db.DB().Create(&node).Error)
	dev := models.GPIODevice{Name: "d", PinNumber: 17, NodeID: node.ID}
	require.NoError(t, db.DB().Create(&dev).Error)
	require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: dev.ID, Value: 1, Timestamp: time.Now()}).Error)
}
