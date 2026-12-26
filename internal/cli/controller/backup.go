package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/storage"
)

// backupBeforeFleet copies the database to <data_dir>/backups before replication
// first starts, and checks the copy. The copy is a consistent snapshot made by
// SQLite itself (VACUUM INTO), so it is safe while the controller is running. If
// it cannot be made or does not pass SQLite's integrity check, an error is
// returned and the caller must change nothing: joining or seeding a fleet
// rewrites shared records, and this copy is the way back.
func backupBeforeFleet(db *storage.Database, dataDir string, now time.Time) (string, error) {
	return databaseCopy(db, dataDir, "pre-fleet", now)
}

// databaseCopy makes the checked copy <data_dir>/backups/<prefix>-<time>.db that backupBeforeFleet describes.
func databaseCopy(db *storage.Database, dataDir, prefix string, now time.Time) (string, error) {
	dir := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the backup folder: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { // an older, looser folder is tightened too
		return "", fmt.Errorf("protect the backup folder: %w", err)
	}
	// A name that is not taken: an earlier backup is never overwritten.
	stamp := now.UTC().Format("20060102T150405Z")
	path := filepath.Join(dir, prefix+"-"+stamp+".db")
	for i := 1; ; i++ {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			break
		}
		path = filepath.Join(dir, fmt.Sprintf("%s-%s-%d.db", prefix, stamp, i))
	}
	if err := db.DB().Exec("VACUUM INTO ?", path).Error; err != nil {
		return "", fmt.Errorf("back up the database to %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("protect the backup %s: %w", path, err)
	}
	if err := checkBackup(path); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// checkBackup opens the copy on its own and runs SQLite's integrity check.
func checkBackup(path string) error {
	copyDB, err := gorm.Open(storage.SQLite(path), &gorm.Config{})
	if err != nil {
		return fmt.Errorf("open the backup %s: %w", path, err)
	}
	if sqlDB, derr := copyDB.DB(); derr == nil {
		defer sqlDB.Close()
	}
	var result string
	if err := copyDB.Raw("PRAGMA integrity_check").Scan(&result).Error; err != nil {
		return fmt.Errorf("check the backup %s: %w", path, err)
	}
	if result != "ok" {
		return fmt.Errorf("the backup %s failed SQLite's integrity check: %s", path, result)
	}
	return nil
}
