package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/glebarez/go-sqlite"
)

// minorUpgraded is a server saved on v1.34 with an etcd snapshot, then upgraded to v1.35.
func minorUpgraded(t *testing.T) (*K3sUpgrader, *upgradeFake, string) {
	t.Helper()
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	db := filepath.Join(u.paths.DataDir, "server", "db")
	must(t, os.MkdirAll(filepath.Join(db, "etcd"), 0o755))
	must(t, os.MkdirAll(filepath.Join(db, "snapshots"), 0o755))
	snap := filepath.Join(db, "snapshots", "pc-r1-node-1735000000")
	must(t, os.WriteFile(snap, []byte("snapshot"), 0o600))
	if _, err := u.Save(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	release(f, "v1.35.0+k3s1", "v1.35.0+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.35.0+k3s1"))
	return u, f, snap
}

func TestDatastoreStepsRestoreAnEtcdSnapshotInOrder(t *testing.T) {
	u, f, snap := minorUpgraded(t)
	ctx := context.Background()
	info, err := u.RestoreDatastore(ctx, "r1", DatastoreCheck)
	must(t, err)
	if info.Version != "v1.34.1+k3s1" || info.Snapshot != snap || info.SnapshotUnix == 0 {
		t.Fatalf("info %+v", info)
	}

	// nothing runs before the stop step
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "run stop first") {
		t.Fatalf("restore before stop: %v", err)
	}
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreStop)
	must(t, err)
	// not while K3s runs
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("restore while running: %v", err)
	}
	// the snapshot cannot be restored into the newer K3s
	must(t, os.WriteFile(u.paths.Binary, []byte("v1.35.0+k3s1\n"), 0o755))
	f.failOn = "is-active"
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "put the saved K3s back first") {
		t.Fatalf("restore with the new binary: %v", err)
	}
	f.failOn = ""
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreStop)
	must(t, err)
	if v, _ := u.runningVersion(ctx); v != "v1.34.1+k3s1" || !f.ran("systemctl stop k3s") {
		t.Fatalf("after stop: %s %v", v, f.cmds)
	}
	f.failOn = "is-active"
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreRestore)
	must(t, err)
	if !f.ran("server --cluster-reset --cluster-reset-restore-path=" + snap) {
		t.Fatalf("no cluster reset: %v", f.cmds)
	}
	f.failOn = ""
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreStart)
	must(t, err)
	if !f.ran("systemctl start k3s") {
		t.Fatalf("not started: %v", f.cmds)
	}
}

func TestDatastoreMoveAsideKeepsTheDatastoreAndOnlyWhenStopped(t *testing.T) {
	u, f, _ := minorUpgraded(t)
	ctx := context.Background()
	_, err := u.RestoreDatastore(ctx, "r1", DatastoreStop)
	must(t, err)
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreMoveAside); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("move while running: %v", err)
	}
	f.failOn = "is-active"
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreMoveAside)
	must(t, err)
	server := filepath.Join(u.paths.DataDir, "server")
	if _, err := os.Stat(filepath.Join(server, "db")); !os.IsNotExist(err) {
		t.Fatalf("db is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(server, "db.pictl-r1", "etcd")); err != nil {
		t.Fatalf("the datastore was not kept: %v", err)
	}
	// repeating it changes nothing
	_, err = u.RestoreDatastore(ctx, "r1", DatastoreMoveAside)
	must(t, err)
}

func TestDatastoreRestoreOfASQLiteServerKeepsTheCurrentFile(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	ctx := context.Background()
	db := filepath.Join(u.paths.DataDir, "server", "db")
	must(t, os.MkdirAll(db, 0o755))
	must(t, os.WriteFile(filepath.Join(db, "state.db"), []byte("old"), 0o600))
	if _, err := u.Save(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(db, "state.db"), []byte("newer cluster state"), 0o600))
	_, err := u.RestoreDatastore(ctx, "r2", DatastoreStop)
	must(t, err)
	f.failOn = "is-active"
	info, err := u.RestoreDatastore(ctx, "r2", DatastoreRestore)
	must(t, err)
	if info.Snapshot != "state.db" {
		t.Fatalf("info %+v", info)
	}
	got, _ := os.ReadFile(filepath.Join(db, "state.db"))
	if string(got) != "old" {
		t.Fatalf("restored %q", got)
	}
	kept, _ := filepath.Glob(filepath.Join(db, "state.db.pictl-*"))
	if len(kept) != 1 {
		t.Fatalf("the newer file was not kept: %v", kept)
	}
	if b, _ := os.ReadFile(kept[0]); string(b) != "newer cluster state" {
		t.Fatalf("kept %q", b)
	}
}

func TestDatastoreStepsRefuseWhatTheyCannotDo(t *testing.T) {
	u, f, snap := minorUpgraded(t)
	ctx := context.Background()
	for _, bad := range []string{"../r1", "", "a b"} {
		if _, err := u.RestoreDatastore(ctx, bad, DatastoreCheck); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if _, err := u.RestoreDatastore(ctx, "nope", DatastoreCheck); err == nil {
		t.Fatal("an unknown restore point was accepted")
	}
	if _, err := u.RestoreDatastore(ctx, "r1", "format"); err == nil || !strings.Contains(err.Error(), "unknown datastore step") {
		t.Fatalf("unknown step: %v", err)
	}
	// the snapshot went missing
	must(t, os.Remove(snap))
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreCheck); err == nil || !strings.Contains(err.Error(), "not on this server any more") {
		t.Fatalf("missing snapshot: %v", err)
	}
	// the saved binary no longer matches its checksum
	f.failOn = ""
	must(t, os.WriteFile(filepath.Join(u.paths.RestoreDir, "r1", "k3s"), []byte("tampered"), 0o755))
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreStop); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered binary: %v", err)
	}
}

func TestDatastoreOnAWorkerStopsAndSwapsBackButNeverRestores(t *testing.T) {
	u, f := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	ctx := context.Background()
	if _, err := u.Save(ctx, "w1"); err != nil {
		t.Fatal(err)
	}
	release(f, "v1.35.0+k3s1", "v1.35.0+k3s1")
	must(t, u.Upgrade(ctx, "v1.35.0+k3s1"))
	_, err := u.RestoreDatastore(ctx, "w1", DatastoreStop)
	must(t, err)
	if v, _ := u.runningVersion(ctx); v != "v1.34.1+k3s1" || !f.ran("systemctl stop k3s-agent") {
		t.Fatalf("after stop: %s %v", v, f.cmds)
	}
	f.failOn = "is-active"
	if _, err := u.RestoreDatastore(ctx, "w1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "only a server") {
		t.Fatalf("worker restore: %v", err)
	}
	if _, err := u.RestoreDatastore(ctx, "w1", DatastoreMoveAside); err != nil {
		t.Fatalf("a worker has nothing to move: %v", err)
	}
}

// sqliteWithRows makes a database of n rows; keepLog leaves the write-ahead log unmerged, as after a crash.
func sqliteWithRows(t *testing.T, path string, n int, keepLog bool) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "CREATE TABLE t (n INTEGER)"} {
		_, err := db.Exec(q)
		must(t, err)
	}
	for i := 0; i < n; i++ {
		_, err := db.Exec("INSERT INTO t VALUES (?)", i)
		must(t, err)
	}
	if !keepLog {
		_, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		must(t, err)
	}
	if !keepLog {
		must(t, db.Close())
		return nil
	}
	return db
}

func countRows(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	var n int
	must(t, db.QueryRow("SELECT count(*) FROM t").Scan(&n))
	return n
}

// copyCrashState copies a database with its log and shared memory file while it is still open, as a crash leaves it.
func copyCrashState(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(from + suffix)
		if os.IsNotExist(err) {
			continue
		}
		must(t, err)
		must(t, os.WriteFile(to+suffix, b, 0o600))
	}
}

func TestDatastoreRestoreIgnoresALeftoverSQLiteLog(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	ctx := context.Background()
	db := filepath.Join(u.paths.DataDir, "server", "db")
	must(t, os.MkdirAll(db, 0o755))
	live := filepath.Join(db, "state.db")
	_ = sqliteWithRows(t, live, 100, false)
	if _, err := u.Save(ctx, "r3"); err != nil {
		t.Fatal(err)
	}
	// 500 newer rows that only exist in the log of a database that was never closed
	scratch := filepath.Join(t.TempDir(), "state.db")
	open := sqliteWithRows(t, scratch, 600, true)
	must(t, os.Remove(live))
	copyCrashState(t, scratch, live)
	must(t, open.Close())
	if _, err := os.Stat(live + "-wal"); err != nil {
		t.Fatalf("the test needs a leftover log: %v", err)
	}
	_, err := u.RestoreDatastore(ctx, "r3", DatastoreStop)
	must(t, err)
	f.failOn = "is-active"
	_, err = u.RestoreDatastore(ctx, "r3", DatastoreRestore)
	must(t, err)
	if n := countRows(t, live); n != 100 {
		t.Fatalf("restored database has %d rows, want the saved 100", n)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(live + suffix); err == nil {
			t.Fatalf("the old %s is still beside the restored database", suffix)
		}
	}
	kept, _ := filepath.Glob(live + ".pictl-*")
	if len(kept) != 3 {
		t.Fatalf("the current database, its log and its memory file should all be kept under one name: %v", kept)
	}
}

func TestDatastoreRestoreNeedsFreeSpaceAndKeepsTheLiveFileOnFailure(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	ctx := context.Background()
	db := filepath.Join(u.paths.DataDir, "server", "db")
	must(t, os.MkdirAll(db, 0o755))
	live := filepath.Join(db, "state.db")
	must(t, os.WriteFile(live, []byte("old"), 0o600))
	if _, err := u.Save(ctx, "r4"); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(live, []byte("current"), 0o600))
	_, err := u.RestoreDatastore(ctx, "r4", DatastoreStop)
	must(t, err)
	f.failOn = "is-active"
	u.free = func(string) (uint64, error) { return 10, nil }
	if _, err := u.RestoreDatastore(ctx, "r4", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Fatalf("a full disk: %v", err)
	}
	if b, _ := os.ReadFile(live); string(b) != "current" {
		t.Fatalf("the live file changed: %q", b)
	}
	if _, err := u.RestoreDatastore(ctx, "r4", DatastoreStart); err == nil || !strings.Contains(err.Error(), "aside or restore it first") {
		t.Fatalf("start after a refused restore: %v", err)
	}
	u.free = func(string) (uint64, error) { return 0, fmt.Errorf("no statfs") }
	if _, err := u.RestoreDatastore(ctx, "r4", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("unknown space: %v", err)
	}
	// with room it can be run again after the failure
	u.free = func(string) (uint64, error) { return 1 << 40, nil }
	_, err = u.RestoreDatastore(ctx, "r4", DatastoreRestore)
	must(t, err)
	if b, _ := os.ReadFile(live); string(b) != "old" {
		t.Fatalf("restored %q", b)
	}
	// the etcd restore needs room as well
	e, ef, _ := minorUpgraded(t)
	_, err = e.RestoreDatastore(ctx, "r1", DatastoreStop)
	must(t, err)
	ef.failOn = "is-active"
	e.free = func(string) (uint64, error) { return 1, nil }
	if _, err := e.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Fatalf("etcd on a full disk: %v", err)
	}
	if ef.ran("--cluster-reset") {
		t.Fatalf("the reset ran: %v", ef.cmds)
	}
}

func TestDatastoreARestoreThatFailsHalfWayCanOnlyBeRunAgain(t *testing.T) {
	u, f, _ := minorUpgraded(t)
	ctx := context.Background()
	step := func(s string) error { _, err := u.RestoreDatastore(ctx, "r1", s); return err }
	must(t, step(DatastoreStop))
	f.failOn = "cluster-reset"
	u.runner = &stoppedRunner{upgradeFake: f} // the service counts as stopped
	if err := step(DatastoreRestore); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("failed reset: %v", err)
	}
	if err := step(DatastoreStart); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("start after a half-done restore: %v", err)
	}
	if err := step(DatastoreMoveAside); err == nil || !strings.Contains(err.Error(), "already got as far as") {
		t.Fatalf("move_aside after a half-done restore: %v", err)
	}
	f.failOn = ""
	must(t, step(DatastoreRestore))
	must(t, step(DatastoreStart))
}

// stoppedRunner answers is-active as "not running" and passes everything else to the fake.
type stoppedRunner struct{ *upgradeFake }

func (r *stoppedRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
		return nil, errors.New("inactive")
	}
	return r.upgradeFake.Run(ctx, env, name, args...)
}

func TestDatastoreSnapshotIsCheckedBeforeAnythingStopsOrMoves(t *testing.T) {
	ctx := context.Background()
	u, f, snap := minorUpgraded(t)
	before, _ := os.ReadFile(u.paths.Binary)
	notStopped := func(what string) {
		t.Helper()
		if f.ran("systemctl stop") {
			t.Fatalf("%s: K3s was stopped: %v", what, f.cmds)
		}
		if b, _ := os.ReadFile(u.paths.Binary); string(b) != string(before) {
			t.Fatalf("%s: the binary was swapped", what)
		}
	}
	// changed after it was saved
	must(t, os.WriteFile(snap, []byte("snapshot but different"), 0o600))
	for _, step := range []string{DatastoreCheck, DatastoreStop} {
		if _, err := u.RestoreDatastore(ctx, "r1", step); err == nil || !strings.Contains(err.Error(), "bytes") {
			t.Fatalf("%s with a changed snapshot: %v", step, err)
		}
	}
	notStopped("changed size")
	// same size, other content
	must(t, os.WriteFile(snap, []byte("SNAPSHOT"), 0o600))
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreStop); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("stop with other content: %v", err)
	}
	notStopped("other content")
	// gone
	must(t, os.Remove(snap))
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreStop); err == nil || !strings.Contains(err.Error(), "not on this server any more") {
		t.Fatalf("stop without a snapshot: %v", err)
	}
	notStopped("gone")
	// and later steps check again: the snapshot changing between stop and move_aside is still caught
	must(t, os.WriteFile(snap, []byte("snapshot"), 0o600))
	_, err := u.RestoreDatastore(ctx, "r1", DatastoreStop)
	must(t, err)
	f.failOn = "is-active"
	must(t, os.WriteFile(snap, []byte("SNAPSHOT"), 0o600))
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreMoveAside); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("move_aside with other content: %v", err)
	}
	if _, err := os.Stat(filepath.Join(u.paths.DataDir, "server", "db", "etcd")); err != nil {
		t.Fatalf("the datastore moved: %v", err)
	}
}

func TestDatastoreStopNeedsRoomBeforeItStopsAnything(t *testing.T) {
	u, f, _ := minorUpgraded(t)
	u.free = func(string) (uint64, error) { return 1, nil }
	if _, err := u.RestoreDatastore(context.Background(), "r1", DatastoreStop); err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Fatalf("stop on a full disk: %v", err)
	}
	if f.ran("systemctl stop") {
		t.Fatalf("K3s was stopped: %v", f.cmds)
	}
}

func TestDatastoreRestorePointWithoutASnapshotChecksumIsNotTrusted(t *testing.T) {
	ctx := context.Background()
	u, f, _ := minorUpgraded(t)
	must(t, os.Remove(filepath.Join(u.paths.RestoreDir, "r1", snapshotSumFile)))
	for _, step := range []string{DatastoreCheck, DatastoreStop} {
		if _, err := u.RestoreDatastore(ctx, "r1", step); err == nil || !strings.Contains(err.Error(), "older version") {
			t.Fatalf("%s: %v", step, err)
		}
	}
	if f.ran("systemctl stop") {
		t.Fatalf("K3s was stopped: %v", f.cmds)
	}
}

func TestDatastoreCancelPutsTheRunningK3sBackWhileNoDataMoved(t *testing.T) {
	u, f, _ := minorUpgraded(t)
	ctx := context.Background()
	step := func(s string) error { _, err := u.RestoreDatastore(ctx, "r1", s); return err }
	if err := step(DatastoreCancel); err == nil || !strings.Contains(err.Error(), "nothing was stopped") {
		t.Fatalf("cancel before stop: %v", err)
	}
	// stop failed after K3s was down but before the binary was swapped: no step is recorded, the service is down
	f.failOn = "is-active"
	must(t, step(DatastoreCancel))
	if v, _ := u.runningVersion(ctx); v != "v1.35.0+k3s1" || !f.ran("systemctl start k3s") {
		t.Fatalf("cancel after a half-done stop: %s %v", v, f.cmds)
	}
	f.failOn = ""
	must(t, step(DatastoreStop))
	must(t, step(DatastoreStop)) // a repeated stop must not lose the K3s that was running
	if v, _ := u.runningVersion(ctx); v != "v1.34.1+k3s1" {
		t.Fatalf("after stop: %s", v)
	}
	must(t, step(DatastoreCancel))
	if v, _ := u.runningVersion(ctx); v != "v1.35.0+k3s1" {
		t.Fatalf("after cancel the node runs %s, want the version it was running", v)
	}
	if !f.ran("systemctl start k3s") {
		t.Fatalf("not started: %v", f.cmds)
	}
	must(t, step(DatastoreCancel)) // repeat: nothing
	for _, s := range []string{DatastoreMoveAside, DatastoreRestore, DatastoreStart} {
		if err := step(s); err == nil {
			t.Fatalf("%s after cancel was accepted", s)
		}
	}
	// the person can try again
	must(t, step(DatastoreStop))
	if v, _ := u.runningVersion(ctx); v != "v1.34.1+k3s1" {
		t.Fatalf("second stop: %s", v)
	}
	// once data moved there is no way back by cancel
	f.failOn = "is-active"
	must(t, step(DatastoreMoveAside))
	if err := step(DatastoreCancel); err == nil || !strings.Contains(err.Error(), "data has been moved") {
		t.Fatalf("cancel after move_aside: %v", err)
	}
}

func TestDatastoreSnapshotNameFromTheRestorePointIsChecked(t *testing.T) {
	u, _, _ := minorUpgraded(t)
	must(t, os.WriteFile(filepath.Join(u.paths.RestoreDir, "r1", "snapshot"), []byte("../*\n"), 0o600))
	if _, err := u.RestoreDatastore(context.Background(), "r1", DatastoreCheck); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("odd name: %v", err)
	}
}

func TestDatastoreStepsRunInOrderAndRepeatsAreHarmless(t *testing.T) {
	u, f, snap := minorUpgraded(t)
	ctx := context.Background()
	step := func(s string) error { _, err := u.RestoreDatastore(ctx, "r1", s); return err }
	for _, s := range []string{DatastoreMoveAside, DatastoreRestore, DatastoreStart} {
		if err := step(s); err == nil || !strings.Contains(err.Error(), "stop") {
			t.Fatalf("%s before stop: %v", s, err)
		}
	}
	must(t, step(DatastoreStop))
	must(t, step(DatastoreStop)) // the same step again
	if err := step(DatastoreStart); err == nil || !strings.Contains(err.Error(), "aside or restore it first") {
		t.Fatalf("start right after stop on a server: %v", err)
	}
	f.failOn = "is-active"
	must(t, step(DatastoreRestore))
	resets := func() int {
		n := 0
		for _, c := range f.cmds {
			if strings.Contains(c, "--cluster-reset-restore-path="+snap) {
				n++
			}
		}
		return n
	}
	if resets() != 1 {
		t.Fatalf("resets: %d", resets())
	}
	must(t, step(DatastoreRestore)) // already done: nothing runs
	if resets() != 1 {
		t.Fatalf("a second restore ran the reset again")
	}
	// a restored datastore must not be moved away, nor the stop run again
	for _, s := range []string{DatastoreMoveAside, DatastoreStop} {
		if err := step(s); err == nil || !strings.Contains(err.Error(), "already got as far as") {
			t.Fatalf("%s after restore: %v", s, err)
		}
	}
	if _, err := os.Stat(filepath.Join(u.paths.DataDir, "server", "db.pictl-r1")); err == nil {
		t.Fatal("the restored datastore was set aside")
	}
	f.failOn = ""
	must(t, step(DatastoreStart))
	starts := len(f.cmds)
	must(t, step(DatastoreStart))
	if len(f.cmds) != starts {
		t.Fatalf("a second start ran something: %v", f.cmds[starts:])
	}
	for _, s := range []string{DatastoreRestore, DatastoreMoveAside, DatastoreStop} {
		if err := step(s); err == nil {
			t.Fatalf("%s after start was accepted", s)
		}
	}
	// the order survives a restart of the agent: it is on disk, not in memory
	if b, _ := os.ReadFile(filepath.Join(u.paths.RestoreDir, "r1", stepFile)); strings.TrimSpace(string(b)) != DatastoreStart {
		t.Fatalf("marker %q", b)
	}
}

func TestDatastoreAServerThatRejoinsMovesAsideThenStarts(t *testing.T) {
	u, f, _ := minorUpgraded(t)
	ctx := context.Background()
	for _, s := range []string{DatastoreStop, DatastoreMoveAside} {
		_, err := u.RestoreDatastore(ctx, "r1", s)
		f.failOn = "is-active"
		must(t, err)
	}
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "already got as far as") {
		t.Fatalf("restore after move_aside: %v", err)
	}
	f.failOn = ""
	_, err := u.RestoreDatastore(ctx, "r1", DatastoreStart)
	must(t, err)
}

// The service file and env file the official install script writes: every argument quoted, K3S_URL and the token in the
// env file beside the unit. The agent installs a first server with --cluster-init and a joining server with K3S_URL.
const (
	realFirstServerUnit = "[Unit]\nDescription=Lightweight Kubernetes\n[Service]\nEnvironmentFile=-/etc/systemd/system/k3s.service.env\nExecStart=/usr/local/bin/k3s \\\n    server \\\n    '--cluster-init' \\\n    '--flannel-iface=eth0' \\\n"
	realJoinedUnit      = "[Unit]\nDescription=Lightweight Kubernetes\n[Service]\nEnvironmentFile=-/etc/systemd/system/k3s.service.env\nExecStart=/usr/local/bin/k3s \\\n    server \\\n"
	realJoinedEnv       = "K3S_URL=https://10.0.0.2:6443\nK3S_TOKEN=K10secret::server:abc\n"
	realSingleUnit      = "[Service]\nExecStart=/usr/local/bin/k3s \\\n    server \\\n"
)

func TestServerJoinModeReadsWhatTheInstallerWrites(t *testing.T) {
	cases := []struct {
		name, unit, env, config string
		init, known             bool
	}{
		{"first server as the installer quotes it", realFirstServerUnit, "", "", true, true},
		{"joined: K3S_URL in the env file", realJoinedUnit, realJoinedEnv, "", false, true},
		{"joined with the address quoted", realJoinedUnit, "K3S_URL='https://10.0.0.2:6443'\n", "", false, true},
		{"joined by --server in the unit", "ExecStart=/k3s server '--server' 'https://a:6443'\n", "", "", false, true},
		{"joined by --server=", "ExecStart=/k3s server --server=https://a:6443\n", "", "", false, true},
		{"nothing says", realSingleUnit, "K3S_TOKEN=x\n", "", false, false},
		{"an empty K3S_URL is nothing", realSingleUnit, "K3S_URL=\n", "", false, false},
		{"config file starts the cluster", realSingleUnit, "", "cluster-init: true\n", true, true},
		{"config file joins", realSingleUnit, "", "server: https://10.0.0.2:6443\ntoken: secret\n", false, true},
		{"both is a joiner", realFirstServerUnit, realJoinedEnv, "", false, true},
	}
	for _, c := range cases {
		dir := t.TempDir()
		unit := filepath.Join(dir, "k3s.service")
		must(t, os.WriteFile(unit, []byte(c.unit), 0o644))
		if c.env != "" {
			must(t, os.WriteFile(unit+".env", []byte(c.env), 0o600))
		}
		cfg := filepath.Join(dir, "etc")
		must(t, os.MkdirAll(filepath.Join(cfg, "config.yaml.d"), 0o755))
		if c.config != "" {
			must(t, os.WriteFile(filepath.Join(cfg, "config.yaml.d", "10.yaml"), []byte(c.config), 0o600))
		}
		if init, known := serverJoinMode(unit, cfg); init != c.init || known != c.known {
			t.Errorf("%s: init %v known %v", c.name, init, known)
		}
	}
	if _, known := serverJoinMode(filepath.Join(t.TempDir(), "missing"), ""); known {
		t.Error("a missing file was understood")
	}
}

func TestDatastoreCanRejoinRefusesTheServerThatStartedTheCluster(t *testing.T) {
	u, _, _ := minorUpgraded(t)
	ctx := context.Background()
	check := func(unit string) error {
		must(t, os.WriteFile(u.paths.ServerUnit, []byte(unit), 0o644))
		_, err := u.RestoreDatastore(ctx, "r1", DatastoreCanRejoin)
		return err
	}
	must(t, os.WriteFile(u.paths.ServerUnit+".env", []byte(realJoinedEnv), 0o600))
	if err := check(realJoinedUnit); err != nil {
		t.Fatalf("a joined server: %v", err)
	}
	must(t, os.Remove(u.paths.ServerUnit+".env"))
	if err := check(realFirstServerUnit); err == nil || !strings.Contains(err.Error(), "updated first") {
		t.Fatalf("the first server: %v", err)
	}
	if err := check(realSingleUnit); err == nil || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("unknown: %v", err)
	}
	// it is read-only: no step is recorded and nothing ran
	if lastStep(filepath.Join(u.paths.RestoreDir, "r1")) != "" {
		t.Fatal("can_rejoin recorded a step")
	}
	// a worker has no datastore
	w, _ := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	_, err := w.Save(ctx, "w1")
	must(t, err)
	if _, err := w.RestoreDatastore(ctx, "w1", DatastoreCanRejoin); err != nil {
		t.Fatalf("worker: %v", err)
	}
}
