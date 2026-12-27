package storage

import (
	"database/sql"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// SQLite returns the GORM dialector for the database at path. It uses a pure Go
// driver: release binaries are built with CGO_ENABLED=0, where a cgo driver is
// only a stub that fails when the control plane opens its database.
func SQLite(path string) gorm.Dialector { return dialectorFor(path, false) }

// SQLiteWithForeignKeys is SQLite with foreign key enforcement on.
func SQLiteWithForeignKeys(path string) gorm.Dialector { return dialectorFor(path, true) }

// dialectorFor returns the dialector for path. A file database gets a pool that starts
// every transaction with BEGIN IMMEDIATE (see immediatePool).
func dialectorFor(path string, foreignKeys bool) gorm.Dialector {
	d := dsn(path, foreignKeys)
	if isMemory(path) {
		return sqlite.Open(d)
	}
	raw, err := sql.Open(sqliteDriverName, d)
	if err != nil {
		// sql.Open only fails for an unknown driver; let gorm report it on first use.
		return sqlite.Open(d)
	}
	return &sqlite.Dialector{DSN: d, Conn: &immediatePool{DB: raw}}
}

// sqliteDriverName is the name the pure Go driver registers.
const sqliteDriverName = "sqlite"

func dsn(path string, foreignKeys bool) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	// busy_timeout: wait for a concurrent writer instead of failing at once.
	// _time_format: keep timestamps in the layout existing databases hold.
	// WAL: readers and writers stop blocking each other. synchronous=FULL syncs the
	// disk on every commit, so no commit that was reported done is lost to a power
	// cut (see durability.go, which also says how cheap writes opt out).
	opts := "_pragma=busy_timeout(15000)&_time_format=sqlite"
	if !isMemory(path) {
		opts += "&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	}
	if foreignKeys {
		opts += "&_pragma=foreign_keys(1)"
	}
	return path + sep + opts
}
