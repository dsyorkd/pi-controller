package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	applogger "github.com/dsyorkd/pi-controller/internal/logger"
)

// open connects to the database at config.Path, optionally migrating it.
//
// The file is created with mode 0600 before SQLite touches it, so the journal
// and WAL files SQLite creates beside it get the same protection, and an
// existing database and its sidecar files are tightened. The database holds
// agent tokens and cluster credentials.
//
// Foreign keys are turned on only when the existing data has no orphans, and a
// database still in the old rollback-journal mode is copied once to
// <path>.before-wal before it is switched to WAL, so there is a way back.
func open(config *Config, logger applogger.Interface, migrate bool) (*Database, error) {
	if config == nil {
		config = DefaultConfig()
	}
	if err := ensureDirExists(dirOf(config.Path)); err != nil {
		return nil, errors.Wrapf(err, "failed to create database directory")
	}
	onDisk := !isMemory(config.Path)
	if onDisk {
		if err := protectFiles(config.Path); err != nil {
			return nil, errors.Wrapf(err, "failed to protect the database file")
		}
		if err := backupBeforeWAL(config.Path, logger); err != nil {
			return nil, err
		}
	}

	database, err := connect(config, logger, false)
	if err != nil {
		return nil, err
	}
	if migrate {
		if err := database.migrate(); err != nil {
			_ = database.Close()
			return nil, errors.Wrapf(err, "failed to migrate database")
		}
	}

	if onDisk {
		// Foreign keys go on after migrations (which rebuild tables) and only if
		// the data already satisfies them.
		orphans, err := foreignKeyViolations(database.db)
		switch {
		case err != nil:
			logger.WithError(err).Warn("Could not check the database's foreign keys; leaving them off")
		case orphans > 0:
			logger.Warnf("The database has %d rows that point at rows that no longer exist (%s); foreign keys stay off until they are cleaned up. Run `pi db check` to list them and `pi db repair` to fix them.", orphans, describeFindings(database.db))
		default:
			_ = database.Close()
			if database, err = connect(config, logger, true); err != nil {
				return nil, err
			}
		}
		if err := protectFiles(config.Path); err != nil {
			_ = database.Close()
			return nil, errors.Wrapf(err, "failed to protect the database files")
		}
	}

	suffix := ""
	if !migrate {
		suffix = " (without migrations)"
	}
	logger.WithField("path", config.Path).Info("Database connection established" + suffix)
	return database, nil
}

// connect opens one pooled connection set, with foreign keys on or off.
func connect(config *Config, logger applogger.Interface, foreignKeys bool) (*Database, error) {
	gormLogger := logger.WithField("component", "database")
	dialector := SQLite(config.Path)
	if foreignKeys {
		dialector = SQLiteWithForeignKeys(config.Path)
	}
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: &gormSlogAdapter{logger: gormLogger, level: levelFunc(config.LogLevel, gormLogger), debug: config.LogLevel == "debug"},
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to connect to database")
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get underlying sql.DB")
	}
	sqlDB.SetMaxOpenConns(config.MaxOpenConns)
	sqlDB.SetMaxIdleConns(config.MaxIdleConns)
	if config.ConnMaxLifetime != "" {
		duration, err := time.ParseDuration(config.ConnMaxLifetime)
		if err != nil {
			logger.Warnf("Invalid conn_max_lifetime '%s', using default 5m", config.ConnMaxLifetime)
			duration = 5 * time.Minute
		}
		sqlDB.SetConnMaxLifetime(duration)
	}
	return &Database{db: db, logger: logger}, nil
}

func levelFunc(level string, l applogger.Interface) func(msg string, args ...interface{}) {
	switch level {
	case "error":
		return l.Error
	case "warn":
		return l.Warn
	default:
		return l.Info
	}
}

func dirOf(path string) string {
	if i := strings.LastIndexAny(path, `/\\`); i > 0 {
		return path[:i]
	}
	return ""
}

func isMemory(path string) bool {
	return path == "" || path == ":memory:" || strings.Contains(path, "mode=memory") || strings.HasPrefix(path, "file::memory:")
}

// sidecars are the files SQLite keeps beside the database.
var sidecars = []string{"", "-wal", "-shm", "-journal"}

// protectFiles creates the database file if needed and sets mode 0600 on it and
// on any journal or WAL file that exists.
func protectFiles(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600) //nolint:gosec // the path is the configured database
	if err != nil {
		return err
	}
	_ = f.Close()
	for _, s := range sidecars {
		if err := os.Chmod(path+s, 0o600); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// foreignKeyViolations counts rows whose references point nowhere.
func foreignKeyViolations(db *gorm.DB) (int, error) {
	rows, err := db.Raw("PRAGMA foreign_key_check").Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// describeFindings names the tables and links behind the foreign key warning, for the log.
func describeFindings(db *gorm.DB) string {
	sqlDB, err := db.DB()
	if err != nil {
		return "which ones is unknown"
	}
	findings, err := CheckForeignKeys(context.Background(), sqlDB)
	if err != nil || len(findings) == 0 {
		return "which ones is unknown"
	}
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%d in %s.%s", f.Count, f.Table, f.Column))
	}
	return strings.Join(parts, ", ")
}

// backupBeforeWAL copies a database that is still in rollback-journal mode, and
// holds data, to <path>.before-wal once, before it is switched to WAL.
//
// The copy is written to <path>.before-wal.tmp, checked with SQLite's integrity
// check, and only then renamed, so a copy that was cut short can never pass for
// the backup. Any failure removes the temporary file and stops the start: the
// database is not switched without a good copy.
func backupBeforeWAL(path string, logger applogger.Interface) error {
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		return nil //nolint:nilerr // a new database has nothing to back up
	}
	backup := path + ".before-wal"
	if _, err := os.Lstat(backup); err == nil {
		return nil // an earlier copy is never overwritten
	}
	raw, err := sql.Open(sqliteDriverName, "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return errors.Wrapf(err, "failed to open %s to back it up", path)
	}
	defer raw.Close()
	var mode string
	if err := raw.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return errors.Wrapf(err, "failed to read the journal mode of %s", path)
	}
	if strings.EqualFold(mode, "wal") {
		return nil
	}

	tmp := backup + ".tmp"
	_ = os.Remove(tmp) // a leftover from an interrupted start
	fail := func(err error) error {
		_ = os.Remove(tmp)
		return err
	}
	// Create the file private before SQLite writes into it (VACUUM INTO accepts an
	// empty file and keeps its mode), so the copy is never readable by others.
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // beside the configured database
	if err != nil {
		return errors.Wrapf(err, "failed to create the backup %s", tmp)
	}
	_ = f.Close()
	if _, err := raw.Exec("VACUUM INTO ?", tmp); err != nil {
		return fail(errors.Wrapf(err, "failed to back up %s before switching it to WAL", path))
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fail(errors.Wrapf(err, "failed to protect the backup %s", tmp))
	}
	afterCopy(tmp)
	if err := checkCopy(tmp); err != nil {
		return fail(errors.Wrapf(err, "the copy of %s did not pass SQLite's integrity check", path))
	}
	if err := os.Rename(tmp, backup); err != nil {
		return fail(errors.Wrapf(err, "failed to put the backup %s in place", backup))
	}
	logger.Info(fmt.Sprintf("Copied the database to %s before switching it to WAL mode", backup))
	return nil
}

// afterCopy is a seam for tests, which damage the copy here.
var afterCopy = func(string) {}

// checkCopy opens the copy on its own and runs SQLite's integrity check.
func checkCopy(path string) error {
	db, err := sql.Open(sqliteDriverName, "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check: %s", result)
	}
	return nil
}
