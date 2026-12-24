package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/logger"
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

func TestAnOldJournalModeDatabaseIsCopiedOnceBeforeItMovesToWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.db")
	// A database as older versions left it: rollback journal, with data.
	old, err := gorm.Open(sqliteDialectForTest(path), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, old.Exec("PRAGMA journal_mode=DELETE").Error)
	require.NoError(t, old.Exec("CREATE TABLE keep (x int)").Error)
	require.NoError(t, old.Exec("INSERT INTO keep VALUES (42)").Error)
	sqlDB, _ := old.DB()
	require.NoError(t, sqlDB.Close())

	db := openAt(t, path)
	assert.Equal(t, "wal", pragma(t, db, "journal_mode"))

	backup := path + ".before-wal"
	st, err := os.Stat(backup)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())

	// A later start does not copy again over the first backup.
	require.NoError(t, os.WriteFile(backup, []byte("marker"), 0o600))
	require.NoError(t, db.Close())
	openAt(t, path)
	got, err := os.ReadFile(backup)
	require.NoError(t, err)
	assert.Equal(t, "marker", string(got))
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
