package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	glebarez "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/migrations"
	"github.com/dsyorkd/pi-controller/internal/models"
)

func openAt(t *testing.T, path string) *Database {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Path = path
	db, err := New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestTheDatabaseAndItsFolderAreOnlyForTheOwner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(dir, "pi.db")
	db := openAt(t, path)
	require.NoError(t, db.DB().Exec("CREATE TABLE IF NOT EXISTS probe (x int)").Error)

	st, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), st.Mode().Perm())
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(f)
		if os.IsNotExist(err) {
			continue
		}
		require.NoError(t, err, f)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm(), f)
	}
}

func TestAnExistingWorldReadableDatabaseIsTightenedOnStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	openAt(t, path).Close()
	require.NoError(t, os.Chmod(path, 0o644))

	openAt(t, path)
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
}

func pragma(t *testing.T, db *Database, name string) string {
	t.Helper()
	var v string
	require.NoError(t, db.DB().Raw("PRAGMA "+name).Scan(&v).Error)
	return v
}

func TestTheDatabaseUsesWALAndEnforcesForeignKeys(t *testing.T) {
	db := openAt(t, filepath.Join(t.TempDir(), "pi.db"))
	assert.Equal(t, "wal", pragma(t, db, "journal_mode"))
	assert.Equal(t, "1", pragma(t, db, "foreign_keys"))
}

// oldDatabase builds a database the way an older version left it: the real
// schema, in the rollback-journal mode, with data in every table that matters.
func oldDatabase(t *testing.T, path string) {
	t.Helper()
	old, err := gorm.Open(glebarez.Open(path+"?_pragma=busy_timeout(5000)&_time_format=sqlite"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, migrations.NewMigrator(old, logger.Default()).Up())
	var mode string
	require.NoError(t, old.Raw("PRAGMA journal_mode").Scan(&mode).Error)
	require.Equal(t, "delete", mode)

	cluster := models.Cluster{Name: "lab"}
	require.NoError(t, old.Create(&cluster).Error)
	for i, mac := range []string{"02:00:00:00:00:01", "02:00:00:00:00:02"} {
		node := models.Node{Name: fmt.Sprintf("pi-%d", i), IPAddress: fmt.Sprintf("192.0.2.%d", i+1), MACAddress: mac, ClusterID: &cluster.ID, AgentToken: "secret-agent-token"}
		require.NoError(t, old.Create(&node).Error)
		dev := models.GPIODevice{Name: "led", PinNumber: 17 + i, NodeID: node.ID}
		require.NoError(t, old.Create(&dev).Error)
		require.NoError(t, old.Create(&models.GPIOReading{DeviceID: dev.ID, Value: 1, Timestamp: time.Now()}).Error)
	}
	require.NoError(t, old.Create(&models.User{Username: "admin", PasswordHash: "hash", Role: "admin"}).Error)
	sqlDB, _ := old.DB()
	require.NoError(t, sqlDB.Close())
}

func count(t *testing.T, db *Database, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.DB().Table(table).Count(&n).Error)
	return n
}

func TestARealOldDatabaseSurvivesTheMoveToWALAndForeignKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	oldDatabase(t, path)

	db := openAt(t, path)
	assert.Equal(t, "wal", pragma(t, db, "journal_mode"))
	assert.Equal(t, "1", pragma(t, db, "foreign_keys"))
	assert.EqualValues(t, 1, count(t, db, "clusters"))
	assert.EqualValues(t, 2, count(t, db, "nodes"))
	assert.EqualValues(t, 2, count(t, db, "gpio_devices"))
	assert.EqualValues(t, 2, count(t, db, "gpio_readings"))
	assert.EqualValues(t, 1, count(t, db, "users"))
	var node models.Node
	require.NoError(t, db.DB().Order("id").First(&node).Error)
	assert.Equal(t, "secret-agent-token", node.AgentToken)

	// The one-time copy holds the same rows and is private.
	backup := path + ".before-wal"
	st, err := os.Stat(backup)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	_, err = os.Stat(backup + ".tmp")
	assert.True(t, os.IsNotExist(err))
	copyDB := openAt(t, backup)
	assert.EqualValues(t, 2, count(t, copyDB, "nodes"))

	// Removing the cluster for good leaves its nodes (cluster_id set to null).
	require.NoError(t, db.DB().Unscoped().Delete(&models.Cluster{}, 1).Error)
	assert.EqualValues(t, 2, count(t, db, "nodes"))
	var withCluster int64
	require.NoError(t, db.DB().Model(&models.Node{}).Where("cluster_id IS NOT NULL").Count(&withCluster).Error)
	assert.Zero(t, withCluster)

	// Removing a node removes its devices and their readings.
	require.NoError(t, db.DB().Unscoped().Delete(&models.Node{}, node.ID).Error)
	assert.EqualValues(t, 1, count(t, db, "gpio_devices"))
	assert.EqualValues(t, 1, count(t, db, "gpio_readings"))
}

func TestALeftoverTempCopyIsReplacedAndTheBackupIsNotAcceptedOnItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	oldDatabase(t, path)
	require.NoError(t, os.WriteFile(path+".before-wal.tmp", []byte("half a copy"), 0o600))

	db := openAt(t, path)
	assert.Equal(t, "wal", pragma(t, db, "journal_mode"))
	_, err := os.Stat(path + ".before-wal.tmp")
	assert.True(t, os.IsNotExist(err), "the leftover is removed")
	copyDB := openAt(t, path+".before-wal")
	assert.EqualValues(t, 2, count(t, copyDB, "nodes"), "the backup is a whole copy, not the leftover")
}

func TestACorruptCopyStopsTheStartAndLeavesNoBackupBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	oldDatabase(t, path)
	afterCopy = func(tmp string) {
		st, err := os.Stat(tmp)
		require.NoError(t, err)
		require.NoError(t, os.Truncate(tmp, st.Size()/2))
	}
	t.Cleanup(func() { afterCopy = func(string) {} })

	cfg := DefaultConfig()
	cfg.Path = path
	_, err := New(cfg, logger.Default())
	require.Error(t, err)
	for _, f := range []string{path + ".before-wal", path + ".before-wal.tmp"} {
		_, serr := os.Stat(f)
		assert.True(t, os.IsNotExist(serr), f)
	}

	// The database was not switched, so the next start (with a good copy) still takes the backup first.
	afterCopy = func(string) {}
	db := openAt(t, path)
	assert.Equal(t, "wal", pragma(t, db, "journal_mode"))
	_, serr := os.Stat(path + ".before-wal")
	assert.NoError(t, serr)
}

func TestForeignKeysStayOffWhileTheDataHasOrphans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	db := openAt(t, path)
	// Plant an orphan with enforcement off on a separate connection.
	raw, err := gorm.Open(sqliteDialectForTest(path), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, raw.Exec("PRAGMA foreign_keys=OFF").Error)
	require.NoError(t, raw.Exec("INSERT INTO gpio_readings (device_id, value, timestamp) VALUES (999, 1, CURRENT_TIMESTAMP)").Error)
	sqlDB, _ := raw.DB()
	require.NoError(t, sqlDB.Close())
	require.NoError(t, db.Close())

	again := openAt(t, path)
	assert.Equal(t, "0", pragma(t, again, "foreign_keys"), "enforcing now would make every write on those tables fail")
}

// sqliteDialectForTest opens path the way the controller does, without
// choosing the foreign key setting.
func sqliteDialectForTest(path string) gorm.Dialector { return SQLite(path) }

func TestRecordGPIOReadingStoresOnlyChangesWhenAsked(t *testing.T) {
	db := openAt(t, filepath.Join(t.TempDir(), "pi.db"))
	node := models.Node{Name: "n", IPAddress: "192.0.2.1", MACAddress: "02:00:00:00:00:01"}
	require.NoError(t, db.DB().Create(&node).Error)
	dev := models.GPIODevice{Name: "d", PinNumber: 17, NodeID: node.ID}
	require.NoError(t, db.DB().Create(&dev).Error)

	added, err := db.RecordGPIOReading(dev.ID, 1, true)
	require.NoError(t, err)
	assert.True(t, added)
	added, err = db.RecordGPIOReading(dev.ID, 1, true)
	require.NoError(t, err)
	assert.False(t, added, "same value again")
	added, err = db.RecordGPIOReading(dev.ID, 0, true)
	require.NoError(t, err)
	assert.True(t, added, "a change")
	added, err = db.RecordGPIOReading(dev.ID, 0, false)
	require.NoError(t, err)
	assert.True(t, added, "writes always store")
	assert.EqualValues(t, 3, count(t, db, "gpio_readings"))
}
