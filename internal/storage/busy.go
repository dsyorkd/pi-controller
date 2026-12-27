package storage

import "strings"

// BusyMessage is what a person is told when the database could not be written in
// time. It names the usual cause, because a bare "database is locked" sends people
// looking at the wrong thing.
const BusyMessage = "The controller's database is busy and its disk may be slow. Nothing was lost; try again in a moment."

// IsBusy reports whether err is SQLite giving up on a lock (SQLITE_BUSY or
// SQLITE_LOCKED): the database file stayed locked past the busy timeout. On a
// slow disk this is the first sign, because each commit holds the lock until the
// disk has finished.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "SQLITE_BUSY") || strings.Contains(m, "SQLITE_LOCKED") ||
		strings.Contains(m, "database is locked") || strings.Contains(m, "database table is locked")
}
