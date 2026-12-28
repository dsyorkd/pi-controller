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

func TestADevicesOnlyReadingSurvivesHoweverOldItIs(t *testing.T) {
	svc, db, dev := gpioFixture(t)
	require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: dev.ID, Value: 1, Timestamp: time.Now().Add(-90 * 24 * time.Hour)}).Error)

	n, err := svc.CleanupOldReadingsContext(context.Background(), 24*time.Hour)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.EqualValues(t, 1, readingCount(t, db))
}

func TestOnlyTheNewestOldReadingOfEachDeviceIsKeptAndTiesGoByID(t *testing.T) {
	svc, db, dev := gpioFixture(t)
	other := models.GPIODevice{Name: "o", PinNumber: 18, NodeID: dev.NodeID, Direction: models.GPIODirectionInput, Status: models.GPIOStatusActive}
	require.NoError(t, db.DB().Create(&other).Error)
	old := time.Now().Add(-72 * time.Hour)
	// dev: three readings at the same instant, other: two at different times.
	var ids []uint
	for i := 0; i < 3; i++ {
		r := models.GPIOReading{DeviceID: dev.ID, Value: float64(i), Timestamp: old}
		require.NoError(t, db.DB().Create(&r).Error)
		ids = append(ids, r.ID)
	}
	require.NoError(t, db.DB().Create(&models.GPIOReading{DeviceID: other.ID, Value: 1, Timestamp: old.Add(-time.Hour)}).Error)
	newest := models.GPIOReading{DeviceID: other.ID, Value: 2, Timestamp: old}
	require.NoError(t, db.DB().Create(&newest).Error)

	n, err := svc.CleanupOldReadingsContext(context.Background(), 24*time.Hour)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	var left []models.GPIOReading
	require.NoError(t, db.DB().Order("id").Find(&left).Error)
	require.Len(t, left, 2)
	assert.Equal(t, ids[2], left[0].ID, "the highest id wins a tie")
	assert.Equal(t, newest.ID, left[1].ID)
}

func TestACleanupLargerThanOneBatchFinishesAndStopsWhenCancelled(t *testing.T) {
	svc, db, dev := gpioFixture(t)
	old := time.Now().Add(-72 * time.Hour)
	rows := make([]models.GPIOReading, 0, 2500)
	for i := 0; i < 2500; i++ {
		rows = append(rows, models.GPIOReading{DeviceID: dev.ID, Value: float64(i), Timestamp: old.Add(time.Duration(i) * time.Second)})
	}
	require.NoError(t, db.DB().CreateInBatches(rows, 500).Error)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n, err := svc.CleanupOldReadingsContext(ctx, 24*time.Hour)
	assert.Error(t, err, "a cancelled context stops the clean-up")
	assert.Zero(t, n)
	assert.EqualValues(t, 2500, readingCount(t, db))

	n, err = svc.CleanupOldReadingsContext(context.Background(), 24*time.Hour)
	require.NoError(t, err)
	assert.EqualValues(t, 2499, n)
	assert.EqualValues(t, 1, readingCount(t, db))
}

// A clock that steps forward makes readings stamped before the step look old: nothing is trimmed for one retention
// period after it, and trimming goes on after that.
func TestTheRetentionGuardWaitsOutAClockStep(t *testing.T) {
	wall := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var mono time.Duration
	g := newRetentionGuard(24*time.Hour, func() time.Time { return wall }, func() time.Duration { return mono })

	mono, wall = mono+time.Hour, wall.Add(time.Hour+20*time.Second) // a little drift is not a step
	g.observe()
	assert.True(t, g.safe(), "no step: trimming is fine")

	mono, wall = mono+5*time.Minute, wall.Add(5*time.Minute+14*24*time.Hour) // the lab case: two weeks in five minutes
	g.observe()
	assert.False(t, g.safe(), "the clock was stepped")

	mono += 23 * time.Hour
	wall = wall.Add(23 * time.Hour)
	g.observe()
	assert.False(t, g.safe(), "still inside one retention period after the step")

	mono += 2 * time.Hour
	wall = wall.Add(2 * time.Hour)
	g.observe()
	assert.True(t, g.safe(), "readings stamped before the step are now really old: trimming goes on")
}

func TestTheRetentionGuardAlsoSeesAStepBack(t *testing.T) {
	wall := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var mono time.Duration
	g := newRetentionGuard(24*time.Hour, func() time.Time { return wall }, func() time.Duration { return mono })
	mono, wall = mono+time.Minute, wall.Add(-48*time.Hour)
	g.observe()
	assert.False(t, g.safe())
}
