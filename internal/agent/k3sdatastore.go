package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The steps of putting a K3s datastore back, one RPC each so the controller can order them across servers and workers.
const (
	DatastoreCheck     = "check"      // read-only: is everything needed still here
	DatastoreStop      = "stop"       // stop K3s and put the saved binary back
	DatastoreMoveAside = "move_aside" // a server that will rejoin: set its own datastore aside (never deleted)
	DatastoreRestore   = "restore"    // the one server that restores the snapshot
	DatastoreStart     = "start"      // start K3s again
)

// K3sDatastoreInfo is what a datastore step says about the restore point.
type K3sDatastoreInfo struct {
	Version      string // the K3s version the snapshot belongs to
	Snapshot     string // the snapshot file (etcd) or "state.db" (SQLite)
	SnapshotUnix int64  // when the snapshot was taken, seconds
}

// RestoreDatastore runs one step of restoring the datastore saved with restore point id. restore and move_aside refuse
// while K3s is running, and restore refuses unless the saved binary is the one installed, so a half-done sequence
// cannot restore a snapshot into a newer K3s. Every step can be repeated.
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
	if u.isServer() {
		snap, serr := u.findSnapshot(dir, id)
		if serr != nil && step != DatastoreStart && step != DatastoreStop && step != DatastoreMoveAside {
			return nil, serr
		}
		if snap != "" {
			info.Snapshot = snap
			at := snap
			if snap == "state.db" {
				at = filepath.Join(dir, "state.db")
			}
			if st, err := os.Stat(at); err == nil {
				info.SnapshotUnix = st.ModTime().Unix()
			}
		}
	}
	if err := verifySaved(dir); err != nil {
		return nil, err
	}
	switch step {
	case DatastoreCheck:
		return info, nil
	case DatastoreStop:
		return info, u.stopAndSwapBack(ctx, dir)
	case DatastoreMoveAside:
		return info, u.moveDatastoreAside(ctx, id)
	case DatastoreRestore:
		return info, u.restoreSnapshot(ctx, dir, info)
	case DatastoreStart:
		if out, err := u.runner.Run(ctx, nil, "systemctl", "start", u.service()); err != nil {
			return nil, fmt.Errorf("start %s: %w: %s", u.service(), err, tail(string(out)))
		}
		return info, nil
	}
	return nil, fmt.Errorf("unknown datastore step %q", step)
}

func (u *K3sUpgrader) stopAndSwapBack(ctx context.Context, dir string) error {
	if out, err := u.runner.Run(ctx, nil, "systemctl", "stop", u.service()); err != nil {
		return fmt.Errorf("stop %s: %w: %s", u.service(), err, tail(string(out)))
	}
	mode, err := fileMode(u.paths.Binary)
	if err != nil {
		return err
	}
	if err := copyFileAtomic(filepath.Join(dir, "k3s"), u.paths.Binary, mode); err != nil {
		return fmt.Errorf("put the saved K3s back: %w", err)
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
	if !u.isServer() {
		return nil // a worker has no datastore
	}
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
	if !u.isServer() {
		return fmt.Errorf("only a server restores a datastore")
	}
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
	if info.Snapshot == "state.db" {
		// SQLite: the saved copy replaces the live file; the one it replaces is kept beside it.
		live := filepath.Join(u.paths.DataDir, "server", "db", "state.db")
		if _, err := os.Stat(live); err == nil {
			if err := os.Rename(live, live+".pictl-"+time.Now().UTC().Format("20060102T150405")); err != nil {
				return fmt.Errorf("keep the current datastore: %w", err)
			}
		}
		if err := copyFileAtomic(filepath.Join(dir, "state.db"), live, 0o600); err != nil {
			return fmt.Errorf("put the saved datastore back: %w", err)
		}
		return nil
	}
	if out, err := u.runner.Run(ctx, nil, u.paths.Binary, "server", "--cluster-reset", "--cluster-reset-restore-path="+info.Snapshot); err != nil {
		return fmt.Errorf("restore the snapshot: %w: %s", err, tail(string(out)))
	}
	return nil
}

// findSnapshot returns the saved datastore of the restore point: the SQLite copy, or the newest etcd snapshot K3s wrote
// under the name the restore point asked for. "" and no error when this server saved none.
func (u *K3sUpgrader) findSnapshot(dir, id string) (string, error) {
	if st, err := os.Stat(filepath.Join(dir, "state.db")); err == nil && !st.IsDir() {
		return "state.db", nil
	}
	snap, _ := os.ReadFile(filepath.Join(dir, "snapshot"))
	name := strings.TrimSpace(string(snap))
	if name == "" {
		return "", fmt.Errorf("no datastore was saved with this restore point (it was taken on a worker, or K3s had none)")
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
