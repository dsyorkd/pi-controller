package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

	// the snapshot cannot be restored into the newer K3s, and not while K3s runs
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreRestore); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("restore while running: %v", err)
	}
	f.failOn = "is-active" // from here the service counts as stopped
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
	if _, err := u.RestoreDatastore(ctx, "r1", DatastoreMoveAside); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("move while running: %v", err)
	}
	f.failOn = "is-active"
	_, err := u.RestoreDatastore(ctx, "r1", DatastoreMoveAside)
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
