package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

// orphanedDB makes a migrated database that holds: two nodes pointing at a deleted
// cluster, one GPIO device pointing at a deleted node with two readings, and one
// healthy node. Foreign keys are off, as they are on a database with orphans.
func orphanedDB(t *testing.T) string {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "o.db")
	db, err := New(cfg, logger.Default())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	raw, err := sql.Open(sqliteDriverName, "file:"+cfg.Path)
	require.NoError(t, err)
	defer raw.Close()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	for _, q := range []string{
		"INSERT INTO nodes (id, name, ip_address, created_at, updated_at, cluster_id) VALUES (1, 'a', '10.0.0.1', '" + now + "', '" + now + "', 77)",
		"INSERT INTO nodes (id, name, ip_address, created_at, updated_at, cluster_id) VALUES (2, 'b', '10.0.0.2', '" + now + "', '" + now + "', 77)",
		"INSERT INTO nodes (id, name, ip_address, created_at, updated_at) VALUES (3, 'c', '10.0.0.3', '" + now + "', '" + now + "')",
		"INSERT INTO gpio_devices (id, name, pin_number, created_at, updated_at, node_id) VALUES (1, 'led', 4, '" + now + "', '" + now + "', 99)",
		"INSERT INTO gpio_readings (device_id, value, timestamp) VALUES (1, 1, '" + now + "')",
		"INSERT INTO gpio_readings (device_id, value, timestamp) VALUES (1, 0, '" + now + "')",
	} {
		_, err := raw.Exec(q)
		require.NoError(t, err, q)
	}
	return cfg.Path
}

func rowsIn(t *testing.T, path, table string) int {
	t.Helper()
	db, err := sql.Open(sqliteDriverName, "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	var n int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

func TestCheckNamesTablesAndRowsWithoutValues(t *testing.T) {
	path := orphanedDB(t)
	findings, err := CheckDatabaseFile(context.Background(), path)
	require.NoError(t, err)
	require.Len(t, findings, 2) // the readings only break after their device is removed
	byTable := map[string]FKFinding{}
	for _, f := range findings {
		byTable[f.Table] = f
	}
	assert.Equal(t, 2, byTable["nodes"].Count)
	assert.Equal(t, "cluster_id", byTable["nodes"].Column)
	assert.Equal(t, FKSetNull, byTable["nodes"].Action)
	assert.Equal(t, 1, byTable["gpio_devices"].Count)
	assert.Equal(t, FKDelete, byTable["gpio_devices"].Action)
	for _, f := range findings {
		assert.True(t, f.Repairable, f.Why)
	}
	// The plan names what it would change, in words and without secrets.
	require.Len(t, byTable["gpio_devices"].Rows, 1)
	assert.Contains(t, byTable["gpio_devices"].Rows[0], "device 1 led, pin 4")
	assert.ElementsMatch(t, []string{"node 1 a", "node 2 b"}, byTable["nodes"].Rows)
}

func TestCheckLeavesTheFileAlone(t *testing.T) {
	path := orphanedDB(t)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = CheckDatabaseFile(context.Background(), path)
	require.NoError(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestRepairPlanChangesNothing(t *testing.T) {
	path := orphanedDB(t)
	rep, err := RepairDatabaseFile(context.Background(), path, "", false)
	require.NoError(t, err)
	assert.False(t, rep.Applied)
	assert.Len(t, rep.Before, 2)
	assert.Equal(t, 3, rowsIn(t, path, "nodes"))
	assert.Equal(t, 2, rowsIn(t, path, "gpio_readings"))
}

func TestRepairAppliesTheDeclaredActionsAfterAVerifiedPrivateCopy(t *testing.T) {
	path := orphanedDB(t)
	backup, err := BackupPath(filepath.Join(filepath.Dir(path), "backups"), "pre-repair", time.Now())
	require.NoError(t, err)

	rep, err := RepairDatabaseFile(context.Background(), path, backup, true)
	require.NoError(t, err)
	assert.True(t, rep.Applied)

	// Nodes keep their rows and lose the dead cluster link; the device and its readings go.
	assert.Equal(t, 3, rowsIn(t, path, "nodes"))
	assert.Equal(t, 0, rowsIn(t, path, "gpio_devices"))
	assert.Equal(t, 0, rowsIn(t, path, "gpio_readings"))
	left, err := CheckDatabaseFile(context.Background(), path)
	require.NoError(t, err)
	assert.Empty(t, left)

	// The copy is the state before, as one complete private file.
	info, err := os.Stat(backup)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(backup))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	assert.Equal(t, 2, rowsIn(t, backup, "gpio_readings"))
	again, err := CheckDatabaseFile(context.Background(), backup)
	require.NoError(t, err)
	assert.Len(t, again, 2)
	_, err = os.Stat(backup + "-wal")
	assert.True(t, os.IsNotExist(err), "the copy needs no write-ahead log beside it")
}

func TestRepairIncludesWhatIsStillInTheWriteAheadLog(t *testing.T) {
	path := orphanedDB(t)
	// A WAL-mode writer that has not been checkpointed, and stays open.
	live, err := sql.Open(sqliteDriverName, "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	defer live.Close()
	live.SetMaxOpenConns(1)
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	_, err = live.Exec("INSERT INTO gpio_readings (device_id, value, timestamp) VALUES (1, 5, '" + now + "')")
	require.NoError(t, err)
	if _, serr := os.Stat(path + "-wal"); serr != nil {
		t.Skip("no write-ahead log was left to test with")
	}

	backup, err := BackupPath(filepath.Join(filepath.Dir(path), "backups"), "pre-repair", time.Now())
	require.NoError(t, err)
	require.NoError(t, backUpVerified(context.Background(), path, backup))
	assert.Equal(t, 3, rowsIn(t, backup, "gpio_readings"), "the copy must hold the commit that was only in the log")
}

func TestUnknownOrUndeclaredLinksBlockEverything(t *testing.T) {
	path := orphanedDB(t)
	raw, err := sql.Open(sqliteDriverName, "file:"+path)
	require.NoError(t, err)
	_, err = raw.Exec("CREATE TABLE widgets (id INTEGER PRIMARY KEY, node_id INTEGER REFERENCES nodes(id))")
	require.NoError(t, err)
	_, err = raw.Exec("INSERT INTO widgets (node_id) VALUES (42)")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	backup, err := BackupPath(filepath.Join(filepath.Dir(path), "backups"), "pre-repair", time.Now())
	require.NoError(t, err)
	rep, err := RepairDatabaseFile(context.Background(), path, backup, true)
	require.NoError(t, err)
	assert.True(t, rep.Blocked)
	assert.False(t, rep.Applied)
	assert.Equal(t, 3, rowsIn(t, path, "nodes"), "nothing may change")
	assert.Equal(t, 1, rowsIn(t, path, "gpio_devices"))
	_, err = os.Stat(backup)
	assert.True(t, os.IsNotExist(err), "no copy is made when nothing will be changed")
	for _, f := range rep.Before {
		if f.Table == "widgets" {
			assert.False(t, f.Repairable)
			assert.Equal(t, FKNone, f.Action)
		}
	}
}

func TestRepairRollsBackWhenTheCheckStillFails(t *testing.T) {
	path := orphanedDB(t)
	raw, err := sql.Open(sqliteDriverName, "file:"+path)
	require.NoError(t, err)
	// Every deleted device brings another orphan back, so the check never gets clean.
	_, err = raw.Exec(`CREATE TRIGGER regrow AFTER DELETE ON gpio_devices BEGIN
		INSERT INTO gpio_devices (name, pin_number, created_at, updated_at, node_id) VALUES ('x', 1, 'now', 'now', 1234);
	END`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	backup, err := BackupPath(filepath.Join(filepath.Dir(path), "backups"), "pre-repair", time.Now())
	require.NoError(t, err)
	_, err = RepairDatabaseFile(context.Background(), path, backup, true)
	require.Error(t, err)
	assert.Equal(t, 3, rowsIn(t, path, "nodes"))
	assert.Equal(t, 1, rowsIn(t, path, "gpio_devices"), "everything must be rolled back")
	assert.Equal(t, 2, rowsIn(t, path, "gpio_readings"))
	nodes, err := sql.Open(sqliteDriverName, "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer nodes.Close()
	var linked int
	require.NoError(t, nodes.QueryRow("SELECT COUNT(*) FROM nodes WHERE cluster_id = 77").Scan(&linked))
	assert.Equal(t, 2, linked)
}

func TestACleanDatabaseHasNothingToRepair(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "c.db")
	db, err := New(cfg, logger.Default())
	require.NoError(t, err)
	require.NoError(t, db.Close())
	rep, err := RepairDatabaseFile(context.Background(), cfg.Path, "", true)
	require.NoError(t, err)
	assert.Empty(t, rep.Before)
	assert.False(t, rep.Applied)
}

func TestPlainTextShowsNoControlOrDirectionCharacters(t *testing.T) {
	for name, in := range map[string]string{
		"escape sequence": "led\x1b[2J\x1b[H",
		"window title":    "led\x1b]0;pwned\x07",
		"carriage return": "ok\rfake line",
		"newline":         "a\nb",
		"C1 control":      "x\u009by",
		"delete":          "x\x7fy",
		"text direction":  "gpio\u202eevil",
		"isolate":         "a\u2066b\u2069c",
		"line separator":  "a\u2028b",
		"zero width":      "a\u200bb",
		"invalid UTF-8":   "a\xffb",
		"mark and tab":    "tab\there",
	} {
		out := PlainText(in)
		for _, r := range out {
			assert.False(t, unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r), "%s: %q", name, out)
		}
		assert.NotEqual(t, in, out, name)
	}
	assert.Equal(t, "plain name, pin 4", PlainText("plain name, pin 4"))
	assert.Equal(t, "caf\u00e9 \u30ce\u30fc\u30c9", PlainText("caf\u00e9 \u30ce\u30fc\u30c9"), "ordinary Unicode is kept")
	assert.Contains(t, PlainText("x\x1b[2J"), `\u001b`)
	long := PlainText(strings.Repeat("a", 500))
	assert.LessOrEqual(t, len([]rune(long)), maxPlainRunes+1)
	assert.True(t, strings.HasSuffix(long, "…"))
}

func TestACheckNeverPrintsAStoredEscapeSequence(t *testing.T) {
	path := orphanedDB(t)
	raw, err := sql.Open(sqliteDriverName, "file:"+path)
	require.NoError(t, err)
	_, err = raw.Exec("UPDATE gpio_devices SET name = char(27) || '[2J' || char(27) || ']0;pwned' || char(7) || char(13) || 'fake' WHERE id = 1")
	require.NoError(t, err)
	_, err = raw.Exec("UPDATE nodes SET name = 'n' || char(27) || '[31m' || char(8238) WHERE id = 1")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	findings, err := CheckDatabaseFile(context.Background(), path)
	require.NoError(t, err)
	for _, f := range findings {
		for _, r := range f.Rows {
			assert.NotContains(t, r, "\x1b")
			assert.NotContains(t, r, "\r")
			assert.NotContains(t, r, "\x07")
			assert.NotContains(t, r, "\u202e")
		}
	}
}

func hasSidecars(path string) bool {
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + s); err == nil {
			return true
		}
	}
	return false
}

func TestACheckOfAStoppedDatabaseCreatesNoFiles(t *testing.T) {
	path := orphanedDB(t)
	require.False(t, hasSidecars(path), "the test database must start without sidecar files")
	_, err := CheckDatabaseFile(context.Background(), path)
	require.NoError(t, err)
	assert.False(t, hasSidecars(path), "pi db check must not leave -wal or -shm beside the database")
	_, err = RepairDatabaseFile(context.Background(), path, "", false)
	require.NoError(t, err)
	assert.False(t, hasSidecars(path), "nor must the plan")
}

func TestACheckSaysSoWhenAControllerStartsDuringIt(t *testing.T) {
	path := orphanedDB(t)
	afterImmutableRead = func() { _ = os.WriteFile(path+"-shm", nil, 0o600) } // a controller opens the database now
	t.Cleanup(func() { afterImmutableRead = func() {} })
	_, err := CheckDatabaseFile(context.Background(), path)
	assert.ErrorIs(t, err, errChangedWhileReading)
}

func TestRepairRefusesWhileAnotherConnectionHasTheDatabaseOpen(t *testing.T) {
	path := orphanedDB(t)
	// A controller: a normal connection in WAL mode that has read from the database.
	live, err := sql.Open(sqliteDriverName, "file:"+path+"?_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	defer live.Close()
	var n int
	require.NoError(t, live.QueryRow("SELECT COUNT(*) FROM nodes").Scan(&n))

	backup, err := BackupPath(filepath.Join(filepath.Dir(path), "backups"), "pre-repair", time.Now())
	require.NoError(t, err)
	_, err = RepairDatabaseFile(context.Background(), path, backup, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was changed")
	_, serr := os.Stat(backup)
	assert.True(t, os.IsNotExist(serr), "a copy of an unchanged database is not kept")
	assert.Equal(t, 3, rowsIn(t, path, "nodes"))
	assert.Equal(t, 1, rowsIn(t, path, "gpio_devices"))
}
