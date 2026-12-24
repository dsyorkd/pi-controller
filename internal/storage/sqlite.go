package storage

import (
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// SQLite returns the GORM dialector for the database at path. It uses a pure Go
// driver: release binaries are built with CGO_ENABLED=0, where a cgo driver is
// only a stub that fails when the control plane opens its database.
func SQLite(path string) gorm.Dialector { return sqlite.Open(dsn(path, false)) }

// SQLiteWithForeignKeys is SQLite with foreign key enforcement on.
func SQLiteWithForeignKeys(path string) gorm.Dialector { return sqlite.Open(dsn(path, true)) }

// sqliteDriverName is the name the pure Go driver registers.
const sqliteDriverName = "sqlite"

func dsn(path string, foreignKeys bool) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	// busy_timeout: wait for a concurrent writer instead of failing at once.
	// _time_format: keep timestamps in the layout existing databases hold.
	// WAL: readers and writers stop blocking each other, and a commit costs fewer
	// SD-card syncs; synchronous=NORMAL is safe with WAL (a crash can lose the
	// last commits but never corrupts the file).
	opts := "_pragma=busy_timeout(5000)&_time_format=sqlite"
	if !isMemory(path) {
		opts += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	if foreignKeys {
		opts += "&_pragma=foreign_keys(1)"
	}
	return path + sep + opts
}
