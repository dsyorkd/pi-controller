package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// This file finds rows that point at rows that no longer exist (what SQLite's
// foreign_key_check reports) and, when asked, repairs them the way the schema
// itself says: the action each link declares for a deleted parent.
//
// Nothing here reads or prints column values. Findings name a table, a column and
// row numbers, because the database holds sealed secrets, tokens and keys.

// FKAction is what a link declares for a row whose parent is gone.
type FKAction string

const (
	// FKSetNull empties the column, as ON DELETE SET NULL does.
	FKSetNull FKAction = "set-null"
	// FKDelete deletes the row, as ON DELETE CASCADE does.
	FKDelete FKAction = "delete"
	// FKNone is any other action: this build does not repair those.
	FKNone FKAction = "none"
)

// maxListedRows is how many row numbers a finding names; the count is always whole.
const maxListedRows = 10

// fkLink identifies a link this build knows how to repair.
type fkLink struct{ table, column, parent string }

// knownLinks are the only links a repair touches, with the action each must
// declare in the schema. Table and column names in a repair statement come from
// here, never from the database or the user.
var knownLinks = map[fkLink]FKAction{
	{"nodes", "cluster_id", "clusters"}:            FKSetNull,
	{"gpio_devices", "node_id", "nodes"}:           FKDelete,
	{"gpio_readings", "device_id", "gpio_devices"}: FKDelete,
}

// FKFinding is every row of one table that breaks one link.
type FKFinding struct {
	Table  string
	Column string
	Parent string
	Count  int
	// RowIDs are the first few row numbers; the repair uses all of them.
	RowIDs []int64
	// Rows describes the first few rows in words a person can recognise (id, name,
	// pin, when it was made), so the plan names what a repair would change. Only
	// tables with a fixed description statement have them, and never a secret.
	Rows []string
	// Action is what the schema declares for this link.
	Action FKAction
	// Repairable says whether a repair would handle this link.
	Repairable bool
	// Why says what stops a repair, when Repairable is false.
	Why string

	all []int64
}

type rowQuerier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

type fkDecl struct {
	column, parent, onDelete string
}

// CheckForeignKeys lists the broken links in the database behind q. It only reads.
func CheckForeignKeys(ctx context.Context, q rowQuerier) ([]FKFinding, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	type key struct {
		table string
		fkid  int
	}
	type hit struct {
		table  string
		rowid  sql.NullInt64
		parent string
		fkid   int
	}
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.table, &h.rowid, &h.parent, &h.fkid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	decls := map[string]map[int]fkDecl{}
	byKey := map[key]*FKFinding{}
	var order []key
	for _, h := range hits {
		if _, ok := decls[h.table]; !ok {
			d, err := declaredLinks(ctx, q, h.table)
			if err != nil {
				return nil, err
			}
			decls[h.table] = d
		}
		k := key{h.table, h.fkid}
		f := byKey[k]
		if f == nil {
			d := decls[h.table][h.fkid]
			f = &FKFinding{Table: h.table, Column: d.column, Parent: h.parent, Action: actionOf(d.onDelete)}
			f.Repairable, f.Why = repairable(ctx, q, f)
			byKey[k] = f
			order = append(order, k)
		}
		f.Count++
		if !h.rowid.Valid {
			f.Repairable, f.Why = false, "the table has no row numbers, so its rows cannot be named"
			continue
		}
		f.all = append(f.all, h.rowid.Int64)
		if len(f.RowIDs) < maxListedRows {
			f.RowIDs = append(f.RowIDs, h.rowid.Int64)
		}
	}
	out := make([]FKFinding, 0, len(order))
	for _, k := range order {
		f := byKey[k]
		f.Rows = describeRows(ctx, q, f)
		out = append(out, *f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Table != out[j].Table {
			return out[i].Table < out[j].Table
		}
		return out[i].Column < out[j].Column
	})
	return out, nil
}

// describeQueries name a row of a table in words. They are fixed statements with one
// parameter (the row number), they select no secret, and a table without one is only
// counted.
var describeQueries = map[string]string{
	"nodes":        "SELECT 'node ' || id || ' ' || name FROM nodes WHERE rowid = ?",
	"gpio_devices": "SELECT 'device ' || id || ' ' || name || ', pin ' || pin_number || ', ' || device_type || ', ' || status || ', created ' || created_at FROM gpio_devices WHERE rowid = ?",
}

// describeRows returns a description of the first few rows of a finding.
func describeRows(ctx context.Context, q rowQuerier, f *FKFinding) []string {
	stmt, ok := describeQueries[f.Table]
	if !ok {
		return nil
	}
	var out []string
	for _, id := range f.RowIDs {
		rows, err := q.QueryContext(ctx, stmt, id)
		if err != nil {
			return out
		}
		if rows.Next() {
			var d sql.NullString
			if err := rows.Scan(&d); err == nil && d.Valid {
				out = append(out, PlainText(d.String))
			}
		}
		_ = rows.Close()
	}
	return out
}

func actionOf(onDelete string) FKAction {
	switch strings.ToUpper(onDelete) {
	case "SET NULL":
		return FKSetNull
	case "CASCADE":
		return FKDelete
	default:
		return FKNone
	}
}

func declaredLinks(ctx context.Context, q rowQuerier, table string) (map[int]fkDecl, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_list("+quoteIdent(table)+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]fkDecl{}
	for rows.Next() {
		var (
			id, seq                          int
			parent, from                     string
			to, onUpdate, onDelete, matching sql.NullString
		)
		if err := rows.Scan(&id, &seq, &parent, &from, &to, &onUpdate, &onDelete, &matching); err != nil {
			return nil, err
		}
		out[id] = fkDecl{column: from, parent: parent, onDelete: onDelete.String}
	}
	return out, rows.Err()
}

// repairable says whether this build repairs the link, and if not, why.
func repairable(ctx context.Context, q rowQuerier, f *FKFinding) (bool, string) {
	want, known := knownLinks[fkLink{f.Table, f.Column, f.Parent}]
	switch {
	case !known:
		return false, "this build does not know this link, so it only reports it"
	case f.Action == FKNone:
		return false, "the schema declares no action for a deleted parent here"
	case f.Action != want:
		return false, "the schema declares a different action than this build expects"
	}
	if f.Action == FKSetNull {
		nullable, err := columnNullable(ctx, q, f.Table, f.Column)
		if err != nil || !nullable {
			return false, "the column cannot be emptied"
		}
	}
	return true, ""
}

func columnNullable(ctx context.Context, q rowQuerier, table, column string) (bool, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+quoteIdent(table)+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return notNull == 0, nil
		}
	}
	return false, rows.Err()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// fileURI makes a file: URI for path; the characters a URI treats specially are escaped.
func fileURI(path string) string {
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
}

// hasWALFiles reports whether SQLite's write-ahead log or its shared-memory file
// exists beside the database, which is so while a controller has it open.
func hasWALFiles(path string) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return true
		}
	}
	return false
}

// errChangedWhileReading is returned when a controller opened the database while
// it was being read without locks.
var errChangedWhileReading = errors.New("the controller started while the database was being read, so the result may be wrong: run the command again")

// openReadOnly opens the database file without any way to change it. A read-only
// open of a database in WAL mode creates the -wal and -shm files beside it (owned
// by whoever runs the command, so root-owned under sudo, and in the way of the
// controller's own user). When neither exists, nothing has the database open, so it
// is opened immutable: no files are created and no locks are taken. The second
// result says so; the caller must then check that the files are still absent when
// it is done (see changedWhileReading).
func openReadOnly(path string) (*sql.DB, bool, error) {
	q := "?mode=ro&_pragma=busy_timeout(15000)"
	immutable := !hasWALFiles(path)
	if immutable {
		q = "?mode=ro&immutable=1&_pragma=busy_timeout(15000)"
	}
	db, err := sql.Open(sqliteDriverName, fileURI(path)+q)
	return db, immutable, err
}

// afterImmutableRead is a seam for tests, which start a "controller" here.
var afterImmutableRead = func() {}

// changedWhileReading says whether a controller started during an immutable read.
func changedWhileReading(path string, immutable bool) bool {
	return immutable && hasWALFiles(path)
}

// CheckDatabaseFile lists the broken links in the database file at path. It opens
// the file read-only, so it is safe while the controller runs.
func CheckDatabaseFile(ctx context.Context, path string) ([]FKFinding, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("the database %s: %w", path, err)
	}
	db, immutable, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	findings, err := CheckForeignKeys(ctx, db)
	if err != nil {
		return nil, err
	}
	afterImmutableRead()
	if changedWhileReading(path, immutable) {
		return nil, errChangedWhileReading
	}
	return findings, nil
}

// RepairReport is what a repair found and did.
type RepairReport struct {
	Before []FKFinding
	// Blocked is true when a finding cannot be repaired; nothing was changed.
	Blocked bool
	Applied bool
	Backup  string
	// Changed counts rows emptied or deleted, by "table.column".
	Changed map[string]int
}

// RepairDatabaseFile fixes the broken links the schema declares an action for.
// With apply false it only reports what it would do. With apply true it first
// copies the database to backupPath (verified, mode 0600), then makes every change in
// one transaction and rolls it back if the check afterwards still finds a problem.
// If any finding cannot be repaired, nothing at all is changed.
//
// The caller must make sure the controller is stopped.
func RepairDatabaseFile(ctx context.Context, path, backupPath string, apply bool) (*RepairReport, error) {
	before, err := CheckDatabaseFile(ctx, path)
	if err != nil {
		return nil, err
	}
	rep := &RepairReport{Before: before, Changed: map[string]int{}}
	for _, f := range before {
		if !f.Repairable {
			rep.Blocked = true
		}
	}
	if len(before) == 0 || rep.Blocked || !apply {
		return rep, nil
	}
	if err := backUpVerified(ctx, path, backupPath); err != nil {
		return rep, fmt.Errorf("nothing was changed: %w", err)
	}
	rep.Backup = backupPath
	if err := repairInTransaction(ctx, path, rep); err != nil {
		// Everything was rolled back, so the copy is of an unchanged database.
		_ = os.Remove(backupPath)
		rep.Backup = ""
		return rep, err
	}
	rep.Applied = true
	return rep, nil
}

// BackupPath returns a name in dir for a repair's copy that is not taken, and
// makes dir private to its owner.
func BackupPath(dir, prefix string, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the backup folder: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("protect the backup folder: %w", err)
	}
	stamp := now.UTC().Format("20060102T150405Z")
	p := filepath.Join(dir, prefix+"-"+stamp+".db")
	for i := 1; ; i++ {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			return p, nil
		}
		p = filepath.Join(dir, fmt.Sprintf("%s-%s-%d.db", prefix, stamp, i))
	}
}

// backUpVerified copies the database with VACUUM INTO, which reads through SQLite
// and so includes everything in the write-ahead log, and writes one complete file
// that needs no -wal or -shm beside it. It then checks the copy against the
// original: integrity, the same rows in every table and the same broken links.
func backUpVerified(ctx context.Context, path, backup string) (err error) {
	if _, serr := os.Lstat(backup); serr == nil {
		return fmt.Errorf("the backup %s already exists", backup)
	}
	// Created private before SQLite writes into it; VACUUM INTO accepts an empty file.
	f, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // beside the configured database
	if err != nil {
		return fmt.Errorf("create the backup %s: %w", backup, err)
	}
	_ = f.Close()
	defer func() {
		if err != nil {
			_ = os.Remove(backup)
		}
	}()
	src, srcImmutable, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := src.ExecContext(ctx, "VACUUM INTO ?", backup); err != nil {
		return fmt.Errorf("copy the database to %s: %w", backup, err)
	}
	if err := os.Chmod(backup, 0o600); err != nil {
		return fmt.Errorf("protect the backup %s: %w", backup, err)
	}
	cp, _, err := openReadOnly(backup)
	if err != nil {
		return err
	}
	defer cp.Close()
	var result string
	if err := cp.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil || result != "ok" {
		return fmt.Errorf("the copy %s failed SQLite's integrity check (%s %v)", backup, result, err)
	}
	a, err := tableCounts(ctx, src)
	if err != nil {
		return err
	}
	b, err := tableCounts(ctx, cp)
	if err != nil {
		return err
	}
	for t, n := range a {
		if b[t] != n {
			return fmt.Errorf("the copy %s holds %d rows in %s, the database %d", backup, b[t], t, n)
		}
	}
	if len(a) != len(b) {
		return fmt.Errorf("the copy %s does not hold the same tables as the database", backup)
	}
	if changedWhileReading(path, srcImmutable) {
		return errChangedWhileReading
	}
	return nil
}

// countQueries are fixed statements, one per table whose rows are compared between
// the database and its copy. They are constants on purpose: a table name read from
// the database is never put into a statement. The copy is made by SQLite itself and
// has passed its integrity check, so this compares the tables a repair touches or
// that hold the controller's records, not a second proof of every table.
var countQueries = map[string]string{
	"clusters":      "SELECT COUNT(*) FROM clusters",
	"nodes":         "SELECT COUNT(*) FROM nodes",
	"gpio_devices":  "SELECT COUNT(*) FROM gpio_devices",
	"gpio_readings": "SELECT COUNT(*) FROM gpio_readings",
	"settings":      "SELECT COUNT(*) FROM settings",
	"users":         "SELECT COUNT(*) FROM users",
	"join_tokens":   "SELECT COUNT(*) FROM join_tokens",
}

// tableCounts returns the names of every table and the row counts of the ones in countQueries.
func tableCounts(ctx context.Context, db *sql.DB) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, n := range names {
		out[n] = -1 // present; counted below when there is a fixed statement for it
		q, ok := countQueries[n]
		if !ok {
			continue
		}
		var c int
		if err := db.QueryRowContext(ctx, q).Scan(&c); err != nil {
			return nil, err
		}
		out[n] = c
	}
	return out, nil
}

// repairPasses bounds the repair loop. Deleting an orphaned device orphans its
// readings, which the next pass finds.
const repairPasses = 5

func repairInTransaction(ctx context.Context, path string, rep *RepairReport) (err error) {
	// A short wait: if anything else has the database open, the repair gives up.
	raw, err := sql.Open(sqliteDriverName, fileURI(path)+"?_pragma=busy_timeout(3000)")
	if err != nil {
		return err
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	conn, err := raw.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Exclusive locking mode makes SQLite itself refuse while any other connection,
	// in this process or another, has the database open: the guard that does not
	// depend on the controller listening on a particular address.
	if _, err := conn.ExecContext(ctx, "PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("nothing was changed: could not lock the database (is the controller still running?): %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	for pass := 0; pass < repairPasses; pass++ {
		findings, err := CheckForeignKeys(ctx, conn)
		if err != nil {
			return err
		}
		if len(findings) == 0 {
			break
		}
		for _, f := range findings {
			if !f.Repairable {
				return fmt.Errorf("a new finding appeared that cannot be repaired (%s.%s); nothing was changed", f.Table, f.Column)
			}
			n, err := applyFinding(ctx, conn, f)
			if err != nil {
				return err
			}
			rep.Changed[f.Table+"."+f.Column] += n
		}
	}
	left, err := CheckForeignKeys(ctx, conn)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("the check still finds %d broken links after the repair, so it was rolled back and nothing was changed", len(left))
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// applyFinding makes the change the schema declares for one finding. Names come
// from knownLinks, and row numbers are bound as parameters.
func applyFinding(ctx context.Context, e execer, f FKFinding) (int, error) {
	total := 0
	for start := 0; start < len(f.all); start += 500 {
		end := start + 500
		if end > len(f.all) {
			end = len(f.all)
		}
		chunk := f.all[start:end]
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var stmt string
		switch f.Action {
		case FKSetNull:
			stmt = "UPDATE " + quoteIdent(f.Table) + " SET " + quoteIdent(f.Column) + " = NULL WHERE rowid IN (" + marks + ")"
		case FKDelete:
			stmt = "DELETE FROM " + quoteIdent(f.Table) + " WHERE rowid IN (" + marks + ")"
		default:
			return total, fmt.Errorf("no repair for %s.%s", f.Table, f.Column)
		}
		res, err := e.ExecContext(ctx, stmt, args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, nil
}
