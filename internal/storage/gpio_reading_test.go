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

	require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: 1, Value: 1, Timestamp: time.Now()}).Error)
}
