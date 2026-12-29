package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// The steps of putting a K3s datastore back, one RPC each so the controller can order them across servers and workers.
const (
	DatastoreCheck     = "check"      // read-only: is everything needed still here
	DatastoreStop      = "stop"       // stop K3s and put the saved binary back
	DatastoreMoveAside = "move_aside" // a server that will rejoin: set its own datastore aside (never deleted)
	DatastoreRestore   = "restore"    // the one server that restores the snapshot
	DatastoreStart     = "start"      // start K3s again
	DatastoreCanRejoin = "can_rejoin" // read-only: is this server set up to rejoin its cluster once its datastore is set aside
	DatastoreCancel    = "cancel"     // after stop, before any data moved: put the K3s that was running back and start it
)

// K3sDatastoreInfo is what a datastore step says about the restore point.
type K3sDatastoreInfo struct {
	Version      string // the K3s version the snapshot belongs to
	Snapshot     string // the snapshot file (etcd) or "state.db" (SQLite)
	SnapshotUnix int64  // when the snapshot was taken, seconds
}

const (
	snapshotSumFile = "snapshot.sum"    // "<sha256> <size>" of the snapshot, written when the restore point is saved
	currentBinary   = "k3s.before-stop" // the K3s that was running when stop swapped the saved one back
	stepFile        = "datastore-step"  // the last datastore step that finished on this node, for this restore point
	stepRestoring   = "restore_started" // the restore began and has not finished: only restore may run again
	// datastoreMargin is kept free beyond the size of what is written.
	datastoreMargin = 64 << 20
)

// RestoreDatastore runs one step of restoring the datastore saved with restore point id. The steps run in one order,
// which is kept on disk beside the restore point: stop, then either move_aside (a server that will rejoin) or restore
// (the one server that restores the snapshot), then start. Repeating the step that just finished does nothing; any
// other order is refused with what has to happen first. move_aside and restore refuse while K3s runs, refuse a snapshot
// that does not match the checksum taken when it was saved (and a restore point that has none, such as one saved before
// checksums existed: it can still be stopped and swapped back, but its datastore is not trusted), and restore refuses
// unless the saved binary is the one installed.
func (u *K3sUpgrader) RestoreDatastore(ctx context.Context, id, step string) (*K3sDatastoreInfo, error) {
	if !restoreIDRe.MatchString(id) {
		return nil, fmt.Errorf("restore point name %q is not allowed", id)
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	ver, err := os.ReadFile(filepath.Join(dir, "version"))
	if err != nil {
		return nil, fmt.Errorf("no saved K3s for %q: %w", id, err)
	}
	info := &K3sDatastoreInfo{Version: strings.TrimSpace(string(ver))}
	if err := verifySaved(dir); err != nil {
		return nil, err
	}
	last := lastStep(dir)
	run, err := u.stepAllowed(ctx, step, last)
	if err != nil {
		return nil, err
	}
	if step == DatastoreCanRejoin {
		return info, u.canRejoin()
	}
	// Everything that can be found out is found out before K3s is stopped: a node must never be down with no way on.
	if u.isServer() && (step == DatastoreCheck || (run && (step == DatastoreStop || step == DatastoreMoveAside || step == DatastoreRestore))) {
		if err := u.checkSnapshot(dir, id, info); err != nil {
			return nil, err
		}
	}
	if u.isServer() && run && step == DatastoreStop {
		if err := u.requireRoomToRestore(dir, info); err != nil {
			return nil, err
		}
	}
	if !run {
		return info, nil
	}
	switch step {
	case DatastoreStop:
		if err := u.stopAndSwapBack(ctx, dir); err != nil {
			return nil, err
		}
	case DatastoreMoveAside:
		if err := u.moveDatastoreAside(ctx, id); err != nil {
			return nil, err
		}
	case DatastoreRestore:
		if err := u.restoreSnapshot(ctx, dir, info); err != nil {
			return nil, fmt.Errorf("%w (the restore did not finish: run restore again, and do not start K3s until it has)", err)
		}
	case DatastoreStart:
		if out, err := u.runner.Run(ctx, nil, "systemctl", "start", u.service()); err != nil {
			return nil, fmt.Errorf("start %s: %w: %s", u.service(), err, tail(string(out)))
		}
	case DatastoreCancel:
		if err := u.cancelStop(ctx, dir); err != nil {
			return nil, err
		}
	default: // check
		return info, nil
	}
	if err := writeFileSynced(filepath.Join(dir, stepFile), []byte(step+"\n")); err != nil {
		return nil, fmt.Errorf("remember that %s finished: %w", step, err)
	}
	return info, nil
}

func lastStep(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, stepFile))
	return strings.TrimSpace(string(b))
}

// stepAllowed says whether step may run after the last finished step. run=false and no error means the step already
// finished (or has nothing to do here) and is a no-op.
func (u *K3sUpgrader) stepAllowed(ctx context.Context, step, last string) (run bool, err error) {
	past := func() error {
		return fmt.Errorf("%s is not possible now: this restore point already got as far as %q", step, last)
	}
	needStop := fmt.Errorf("%s is not possible yet: run stop first", step)
	switch step {
	case DatastoreCheck, DatastoreCanRejoin:
		return false, nil
	case DatastoreStop:
		if last == "" || last == DatastoreStop || last == DatastoreCancel {
			return true, nil
		}
		return false, past()
	case DatastoreCancel:
		switch last {
		case DatastoreStop:
			return true, nil
		case DatastoreCancel:
			return false, nil
		case "":
			// A stop that failed after K3s stopped but before it finished leaves no step on disk: the way back is
			// still open as long as the service is down and no datastore was touched (no step means none was).
			if u.requireStopped(ctx) == nil {
				return true, nil
			}
			return false, fmt.Errorf("cancel is not needed: nothing was stopped")
		}
		return false, fmt.Errorf("cancel is not possible now: this restore point already got as far as %q, and data has been moved or restored", last)
	case DatastoreMoveAside:
		if !u.isServer() {
			return false, nil // a worker has no datastore
		}
		switch last {
		case DatastoreStop:
			return true, nil
		case DatastoreMoveAside:
			return false, nil
		case "":
			return false, needStop
		}
		return false, past()
	case DatastoreRestore:
		if !u.isServer() {
			return false, fmt.Errorf("only a server restores a datastore")
		}
		switch last {
		case DatastoreStop, stepRestoring:
			return true, nil
		case DatastoreRestore:
			return false, nil
		case "":
			return false, needStop
		}
		return false, past()
	case DatastoreStart:
		switch last {
		case DatastoreMoveAside, DatastoreRestore:
			return true, nil
		case DatastoreStop:
			if u.isServer() {
				return false, fmt.Errorf("start is not possible yet: set this server's datastore aside or restore it first")
			}
			return true, nil
		case DatastoreStart:
			return false, nil
		case stepRestoring:
			return false, fmt.Errorf("start is not possible: the restore did not finish. Run restore again; the datastore that was there is kept beside it")
		}
		return false, needStop
	}
	return false, fmt.Errorf("unknown datastore step %q", step)
}

// canRejoin says whether a server can set its datastore aside and come back into its cluster. The server that started
// the cluster (--cluster-init) cannot: it would start a new, empty one. A worker has no datastore, so it can.
func (u *K3sUpgrader) canRejoin() error {
	if !u.isServer() {
		return nil
	}
	init, known := serverJoinMode(u.paths.ServerUnit, u.paths.ConfigDir)
	switch {
	case !known:
		return errors.New("cannot tell how this server joined its cluster (its service file has neither --server nor --cluster-init), so it cannot be trusted to rejoin after its datastore is set aside")
	case init:
		return errors.New("this server started its cluster (--cluster-init): with its datastore set aside it would start a new cluster instead of rejoining. It has to be the server that restores, so it must be updated first")
	}
	return nil
}

// checkSnapshot finds the saved datastore, fills in info and verifies it against the checksum taken when it was saved.
func (u *K3sUpgrader) checkSnapshot(dir, id string, info *K3sDatastoreInfo) error {
	snap, err := u.findSnapshot(dir, id)
	if err != nil {
		return err
	}
	at := u.snapshotPath(dir, snap)
	if err := verifySnapshot(dir, at); err != nil {
		return err
	}
	info.Snapshot = snap
	if st, err := os.Stat(at); err == nil {
		info.SnapshotUnix = st.ModTime().Unix()
	}
	return nil
}

// snapshotPath is where a snapshot name from findSnapshot lives.
func (u *K3sUpgrader) snapshotPath(dir, snap string) string {
	if snap == "state.db" {
		return filepath.Join(dir, "state.db")
	}
	return snap
}

// snapshotSum is the "<sha256> <size>" line saved with a restore point for its snapshot.
func (u *K3sUpgrader) snapshotSum(dir, id, snapName string) (string, error) {
	at := filepath.Join(dir, "state.db")
	if snapName != "state.db" {
		found, err := u.findSnapshot(dir, id, snapName)
		if err != nil {
			return "", fmt.Errorf("find the snapshot just taken: %w", err)
		}
		at = found
	}
	st, err := os.Stat(at)
	if err != nil {
		return "", err
	}
	sum, err := k3sFileSum(at)
	if err != nil {
		return "", fmt.Errorf("hash the snapshot: %w", err)
	}
	return fmt.Sprintf("%s %d", sum, st.Size()), nil
}

// verifySnapshot checks the snapshot file against the checksum and size saved with the restore point.
func verifySnapshot(dir, at string) error {
	b, err := os.ReadFile(filepath.Join(dir, snapshotSumFile))
	if err != nil {
		return fmt.Errorf("this restore point has no checksum for its datastore snapshot (it was saved by an older version), so the datastore is not trusted and is not restored: %w", err)
	}
	var want string
	var size int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%s %d", &want, &size); err != nil {
		return fmt.Errorf("the snapshot checksum of this restore point cannot be read: %w", err)
	}
	st, err := os.Stat(at)
	if err != nil {
		return fmt.Errorf("read the saved snapshot: %w", err)
	}
	if st.Size() != size {
		return fmt.Errorf("the saved snapshot is %d bytes but was %d when it was taken: not using it", st.Size(), size)
	}
	got, err := k3sFileSum(at)
	if err != nil {
		return fmt.Errorf("read the saved snapshot: %w", err)
	}
	if got != want {
		return errors.New("the saved snapshot does not match the checksum taken when it was saved: not using it")
	}
	return nil
}

// freeUnder is the space a normal user can still write under path.
func (u *K3sUpgrader) freeUnder(path string) (uint64, error) {
	if u.free != nil {
		return u.free(path)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// requireSpace refuses unless need bytes (plus a margin) are free where path is.
func (u *K3sUpgrader) requireSpace(path string, need int64) error {
	free, err := u.freeUnder(path)
	if err != nil {
		return fmt.Errorf("cannot tell how much disk space is free for the restore: %w", err)
	}
	if need < 0 {
		need = 0
	}
	if want := uint64(need) + datastoreMargin; free < want {
		return fmt.Errorf("not enough disk space for the restore: %d bytes free, about %d needed", free, want)
	}
	return nil
}

// requireRoomToRestore refuses, before anything is stopped, unless the restore (and the copy of the K3s binary that
// stop keeps) will fit.
func (u *K3sUpgrader) requireRoomToRestore(dir string, info *K3sDatastoreInfo) error {
	st, err := os.Stat(u.snapshotPath(dir, info.Snapshot))
	if err != nil {
		return err
	}
	need := st.Size()
	if info.Snapshot != "state.db" {
		need *= 2 // K3s unpacks the snapshot next to the old datastore
	}
	if bin, err := os.Stat(u.paths.Binary); err == nil {
		need += bin.Size()
	}
	return u.requireSpace(filepath.Join(u.paths.DataDir, "server"), need)
}

func (u *K3sUpgrader) stopAndSwapBack(ctx context.Context, dir string) error {
	mode, err := fileMode(u.paths.Binary)
	if err != nil {
		return err
	}
	// Keep the K3s that is running now, so cancel can put it back. A repeated stop keeps the first copy.
	cur, saved := filepath.Join(dir, currentBinary), filepath.Join(dir, "k3s")
	if have, err := k3sFileSum(u.paths.Binary); err != nil {
		return err
	} else if want, err := k3sFileSum(saved); err != nil {
		return err
	} else if have != want {
		if err := copyFileAtomic(u.paths.Binary, cur, mode); err != nil {
			return fmt.Errorf("keep the K3s that is running: %w", err)
		}
	}
	if out, err := u.runner.Run(ctx, nil, "systemctl", "stop", u.service()); err != nil {
		return fmt.Errorf("stop %s: %w: %s", u.service(), err, tail(string(out)))
	}
	if err := copyFileAtomic(filepath.Join(dir, "k3s"), u.paths.Binary, mode); err != nil {
		return fmt.Errorf("put the saved K3s back: %w", err)
	}
	return nil
}

// cancelStop is the way back for a node that was stopped but whose data has not been touched: the K3s that was
// running before the stop goes back in and the service starts again.
func (u *K3sUpgrader) cancelStop(ctx context.Context, dir string) error {
	cur := filepath.Join(dir, currentBinary)
	if _, err := os.Stat(cur); err == nil {
		mode, err := fileMode(u.paths.Binary)
		if err != nil {
			return err
		}
		if err := copyFileAtomic(cur, u.paths.Binary, mode); err != nil {
			return fmt.Errorf("put the K3s that was running back: %w", err)
		}
	}
	if out, err := u.runner.Run(ctx, nil, "systemctl", "start", u.service()); err != nil {
		return fmt.Errorf("start %s: %w: %s", u.service(), err, tail(string(out)))
	}
	return nil
}

// requireStopped refuses while the service is running: a datastore must never be replaced under a live K3s.
func (u *K3sUpgrader) requireStopped(ctx context.Context) error {
	if _, err := u.runner.Run(ctx, nil, "systemctl", "is-active", "--quiet", u.service()); err == nil {
		return fmt.Errorf("%s is still running: stop it first", u.service())
	}
	return nil
}

func (u *K3sUpgrader) moveDatastoreAside(ctx context.Context, id string) error {
	if err := u.requireStopped(ctx); err != nil {
		return err
	}
	db := filepath.Join(u.paths.DataDir, "server", "db")
	if _, err := os.Stat(db); os.IsNotExist(err) {
		return nil // already moved
	} else if err != nil {
		return err
	}
	aside := filepath.Join(u.paths.DataDir, "server", "db.pictl-"+id)
	if _, err := os.Stat(aside); err == nil {
		aside += "." + time.Now().UTC().Format("20060102T150405")
	}
	if err := os.Rename(db, aside); err != nil {
		return fmt.Errorf("set the datastore aside: %w", err)
	}
	return nil
}

func (u *K3sUpgrader) restoreSnapshot(ctx context.Context, dir string, info *K3sDatastoreInfo) error {
	if err := u.requireStopped(ctx); err != nil {
		return err
	}
	cur, err := u.runningVersion(ctx)
	if err != nil {
		return err
	}
	if cur != info.Version {
		return fmt.Errorf("K3s %s is installed but the snapshot belongs to %s: put the saved K3s back first (the stop step)", cur, info.Version)
	}
	server := filepath.Join(u.paths.DataDir, "server")
	st, err := os.Stat(u.snapshotPath(dir, info.Snapshot))
	if err != nil {
		return err
	}
	// From here the datastore may change: until this step finishes, nothing but restore may run.
	begin := func(path string, need int64) error {
		if err := u.requireSpace(path, need); err != nil {
			return err
		}
		return writeFileSynced(filepath.Join(dir, stepFile), []byte(stepRestoring+"\n"))
	}
	if info.Snapshot == "state.db" {
		return u.restoreSQLite(dir, filepath.Join(server, "db"), st.Size(), begin)
	}
	// K3s unpacks the snapshot into a new datastore and keeps the old one beside it.
	if err := begin(server, 2*st.Size()); err != nil {
		return err
	}
	if out, err := u.runner.Run(ctx, nil, u.paths.Binary, "server", "--cluster-reset", "--cluster-reset-restore-path="+info.Snapshot); err != nil {
		return fmt.Errorf("restore the snapshot: %w: %s", err, tail(string(out)))
	}
	return nil
}

// restoreSQLite puts the saved state.db in place. The copy is written and synced beside the live file first, so a full
// disk leaves the live file alone; then the live file, with its write-ahead log and shared memory file (a leftover log
// would be replayed into the restored database), is kept under one timestamped name and the copy renamed into place.
func (u *K3sUpgrader) restoreSQLite(dir, dbDir string, size int64, begin func(string, int64) error) error {
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return err
	}
	if err := begin(dbDir, size); err != nil {
		return err
	}
	live := filepath.Join(dbDir, "state.db")
	fresh := live + ".restoring"
	if err := copyFileAtomic(filepath.Join(dir, "state.db"), fresh, 0o600); err != nil {
		_ = os.Remove(fresh)
		return fmt.Errorf("copy the saved datastore: %w", err)
	}
	keep := live + ".pictl-" + time.Now().UTC().Format("20060102T150405")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(live + suffix); err != nil {
			continue
		}
		if err := os.Rename(live+suffix, keep+suffix); err != nil {
			return fmt.Errorf("keep the current datastore: %w", err)
		}
	}
	if err := os.Rename(fresh, live); err != nil {
		return fmt.Errorf("put the saved datastore back: %w", err)
	}
	return syncDir(dbDir)
}

// findSnapshot returns the saved datastore of the restore point: the SQLite copy, or the newest etcd snapshot K3s wrote
// under the name the restore point asked for. It is an error when none was saved or it is gone.
func (u *K3sUpgrader) findSnapshot(dir, id string, names ...string) (string, error) {
	if st, err := os.Stat(filepath.Join(dir, "state.db")); err == nil && !st.IsDir() {
		return "state.db", nil
	}
	name := ""
	if len(names) > 0 {
		name = names[0]
	} else {
		snap, _ := os.ReadFile(filepath.Join(dir, "snapshot"))
		name = strings.TrimSpace(string(snap))
	}
	if name == "" {
		return "", fmt.Errorf("no datastore was saved with this restore point (it was taken on a worker, or K3s had none)")
	}
	if !restoreIDRe.MatchString(name) {
		return "", fmt.Errorf("the saved snapshot name %q is not allowed", name)
	}
	matches, _ := filepath.Glob(filepath.Join(u.paths.DataDir, "server", "db", "snapshots", name+"-*"))
	if len(matches) == 0 {
		moved, _ := filepath.Glob(filepath.Join(u.paths.DataDir, "server", "db.pictl-"+id+"*", "snapshots", name+"-*"))
		matches = moved
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("the saved etcd snapshot %q is not on this server any more", name)
	}
	sort.Strings(matches)
	return matches[len(matches)-1], nil
}
