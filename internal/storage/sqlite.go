package storage

import (
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// SQLite returns the GORM dialector for the database at path. It uses a pure Go
// driver: release binaries are built with CGO_ENABLED=0, where a cgo driver is
// only a stub that fails when the control plane opens its database.
func SQLite(path string) gorm.Dialector {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	// busy_timeout: wait for a concurrent writer instead of failing at once.
	// _time_format: keep timestamps in the layout existing databases hold.
	return sqlite.Open(path + sep + "_pragma=busy_timeout(5000)&_time_format=sqlite")
}
