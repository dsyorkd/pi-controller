package services

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	testutils "github.com/dsyorkd/pi-controller/internal/testing"
)

func gpioFixture(t *testing.T) (*GPIOService, *storage.Database, models.GPIODevice) {
	t.Helper()
	gdb, cleanup := testutils.SetupTestDBFile(t)
	t.Cleanup(cleanup)
	log := logger.Default()
	db := storage.NewForTestWithDB(gdb, log)
	node := models.Node{Name: "n", IPAddress: "192.0.2.1", MACAddress: "02:00:00:00:00:01"}
	require.NoError(t, gdb.Create(&node).Error)
	dev := models.GPIODevice{Name: "d", PinNumber: 17, NodeID: node.ID, Direction: models.GPIODirectionInput, Status: models.GPIOStatusActive}
	require.NoError(t, gdb.Create(&dev).Error)
	return NewGPIOService(db, log), db, dev
}

func readingCount(t *testing.T, db *storage.Database) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.DB().Model(&models.GPIOReading{}).Count(&n).Error)
	return n
}

func TestReadingTheSameValueAgainDoesNotAddRows(t *testing.T) {
	svc, db, dev := gpioFixture(t)

	for i := 0; i < 5; i++ {
		_, err := svc.Read(dev.ID)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, readingCount(t, db), "five reads of one value store one row")

	require.NoError(t, db.DB().Model(&models.GPIODevice{}).Where("id = ?", dev.ID).UpdateColumn("value", 1).Error)
	_, err := svc.Read(dev.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 2, readingCount(t, db), "a changed value is stored")
}

func TestRetentionDeletesOldReadingsAndKeepsRecentOnes(t *testing.T) {
	svc, db, dev := gpioFixture(t)
	now := time.Now()
	for _, age := range []time.Duration{48 * time.Hour, 25 * time.Hour, time.Hour} {
		require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: dev.ID, Value: 1, Timestamp: now.Add(-age)}).Error)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.RunRetention(ctx, 24*time.Hour)
	require.Eventually(t, func() bool { return readingCount(t, db) == 1 }, 5*time.Second, 20*time.Millisecond)
}

func TestARetentionOfZeroKeepsEverything(t *testing.T) {
	svc, db, dev := gpioFixture(t)
	require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: dev.ID, Value: 1, Timestamp: time.Now().Add(-1000 * time.Hour)}).Error)
	svc.RunRetention(context.Background(), 0)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 1, readingCount(t, db))
}
