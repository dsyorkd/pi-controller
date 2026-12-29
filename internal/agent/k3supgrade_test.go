package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// upgradeFake stands in for the machine: a runner that records commands and answers
// `k3s --version` from the binary's current content, and a fetcher with a release.
type upgradeFake struct {
	mu      sync.Mutex
	cmds    []string
	binPath string
	failOn  string
	files   map[string]string // url -> body
	snapDir string            // where `etcd-snapshot save` leaves its file, as K3s does
}

func (f *upgradeFake) Run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	f.cmds = append(f.cmds, line)
	if f.failOn != "" && strings.Contains(line, f.failOn) {
		return []byte("boom"), errors.New("failed")
	}
	if f.snapDir != "" && len(args) == 4 && args[0] == "etcd-snapshot" && args[1] == "save" {
		if m, _ := filepath.Glob(filepath.Join(f.snapDir, args[3]+"-*")); len(m) == 0 {
			_ = os.MkdirAll(f.snapDir, 0o755)
			_ = os.WriteFile(filepath.Join(f.snapDir, args[3]+"-fake-1"), []byte("snapshot of "+args[3]), 0o600)
		}
	}
	if name == f.binPath && len(args) == 1 && args[0] == "--version" {
		b, err := os.ReadFile(f.binPath)
		if err != nil {
			return nil, err
		}
		return []byte("k3s version " + strings.TrimSpace(string(b)) + " (abc)\n"), nil
	}
	return nil, nil
}

func (f *upgradeFake) fetch(_ context.Context, url string) (io.ReadCloser, error) {
	b, ok := f.files[url]
	if !ok {
		return nil, errors.New("404 " + url)
	}
	return io.NopCloser(strings.NewReader(b)), nil
}

func (f *upgradeFake) ran(sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func newUpgradeEnv(t *testing.T, server bool, current string) (*K3sUpgrader, *upgradeFake) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "k3s")
	must(t, os.MkdirAll(filepath.Dir(bin), 0o755))
	must(t, os.WriteFile(bin, []byte(current+"\n"), 0o755))
	unit := filepath.Join(dir, "k3s.service")
	if server {
		must(t, os.WriteFile(unit, []byte("x"), 0o644))
	}
	f := &upgradeFake{binPath: bin, files: map[string]string{}, snapDir: filepath.Join(dir, "data", "server", "db", "snapshots")}
	u := &K3sUpgrader{
		paths: K3sUpgradePaths{
			K3sPaths:     K3sPaths{Binary: bin, ServerUnit: unit},
			RestoreDir:   filepath.Join(dir, "restore"),
			DataDir:      filepath.Join(dir, "data"),
			DownloadBase: "https://rel",
		},
		runner: f, fetch: f.fetch, arch: "amd64",
	}
	return u, f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func release(f *upgradeFake, version, content string) {
	sum := sha256.Sum256([]byte(content))
	f.files["https://rel/"+version+"/k3s"] = content
	f.files["https://rel/"+version+"/sha256sum-amd64.txt"] = "deadbeef  k3s-arm64\n" + hex.EncodeToString(sum[:]) + "  k3s\n"
}

func TestK3sPatchUpgradeAndRollback(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	must(t, os.MkdirAll(filepath.Join(u.paths.DataDir, "server", "db", "etcd"), 0o755))
	rp, err := u.Save(context.Background(), "r1")
	must(t, err)
	if rp.Version != "v1.34.1+k3s1" || rp.Snapshot != "pc-r1" || !f.ran("etcd-snapshot save --name pc-r1") {
		t.Fatalf("restore %+v cmds %v", rp, f.cmds)
	}
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.34.2+k3s1"))
	if !f.ran("systemctl restart k3s") {
		t.Fatalf("no restart: %v", f.cmds)
	}
	if v, _ := u.runningVersion(context.Background()); v != "v1.34.2+k3s1" {
		t.Fatalf("running %s", v)
	}
	must(t, u.Rollback(context.Background(), "r1"))
	if v, _ := u.runningVersion(context.Background()); v != "v1.34.1+k3s1" {
		t.Fatalf("after rollback %s", v)
	}
	// a second rollback finds it already back and restarts nothing more
	n := len(f.cmds)
	must(t, u.Rollback(context.Background(), "r1"))
	if len(f.cmds) != n+1 { // only the --version read
		t.Fatalf("second rollback ran %v", f.cmds[n:])
	}
}

func TestK3sUpgradeRefusals(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	for _, bad := range []string{"", "latest", "v1.34.2", "v1.34.2+k3s1; rm -rf /", "../v1.34.2+k3s1"} {
		if err := u.Upgrade(context.Background(), bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	// the download does not match the published checksum: the binary stays
	f.files["https://rel/v1.34.2+k3s1/k3s"] = "tampered"
	if err := u.Upgrade(context.Background(), "v1.34.2+k3s1"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err %v", err)
	}
	if v, _ := u.runningVersion(context.Background()); v != "v1.34.1+k3s1" || f.ran("restart") {
		t.Fatalf("binary replaced after a bad checksum: %s %v", v, f.cmds)
	}
	// no entry in the list
	f.files["https://rel/v1.34.3+k3s1/sha256sum-amd64.txt"] = "abc  other\n"
	f.files["https://rel/v1.34.3+k3s1/k3s"] = "x"
	if err := u.Upgrade(context.Background(), "v1.34.3+k3s1"); err == nil {
		t.Fatal("a release with no checksum for this file was accepted")
	}
	// unknown architecture
	u.arch = "riscv64"
	if err := u.Upgrade(context.Background(), "v1.34.2+k3s1"); err == nil {
		t.Fatal("unknown arch accepted")
	}
}

func TestK3sRollbackAcrossMinorIsRefused(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	_, err := u.Save(context.Background(), "r2")
	must(t, err)
	release(f, "v1.35.0+k3s1", "v1.35.0+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.35.0+k3s1"))
	if err := u.Rollback(context.Background(), "r2"); err == nil || !strings.Contains(err.Error(), "minor") {
		t.Fatalf("err %v", err)
	}
	if v, _ := u.runningVersion(context.Background()); v != "v1.35.0+k3s1" {
		t.Fatalf("binary swapped across a minor: %s", v)
	}
}

func TestK3sSaveSQLiteStopsForTheCopyAndAlwaysStarts(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	db := filepath.Join(u.paths.DataDir, "server", "db")
	must(t, os.MkdirAll(db, 0o755))
	must(t, os.WriteFile(filepath.Join(db, "state.db"), []byte("data"), 0o600))
	rp, err := u.Save(context.Background(), "r3")
	must(t, err)
	if rp.Snapshot != "state.db" || !f.ran("systemctl stop k3s") || !f.ran("systemctl start k3s") {
		t.Fatalf("%+v %v", rp, f.cmds)
	}
	if b, _ := os.ReadFile(filepath.Join(u.paths.RestoreDir, "r3", "state.db")); string(b) != "data" {
		t.Fatalf("copy %q", b)
	}
	// a failed snapshot is an error, and the node is not left stopped by a failed copy
	u2, f2 := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	must(t, os.MkdirAll(filepath.Join(u2.paths.DataDir, "server", "db", "etcd"), 0o755))
	f2.failOn = "etcd-snapshot"
	if _, err := u2.Save(context.Background(), "r4"); err == nil {
		t.Fatal("a failed snapshot counted as saved")
	}
}

func TestK3sWorkerSaveHasNoSnapshotAndNamesAreChecked(t *testing.T) {
	u, f := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	rp, err := u.Save(context.Background(), "r5")
	must(t, err)
	if rp.Snapshot != "" || f.ran("etcd-snapshot") {
		t.Fatalf("%+v", rp)
	}
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.34.2+k3s1"))
	if !f.ran("systemctl restart k3s-agent") {
		t.Fatalf("worker restarts k3s-agent: %v", f.cmds)
	}
	for _, id := range []string{"", "../x", "a/b", ".hidden", strings.Repeat("a", 65)} {
		if _, err := u.Save(context.Background(), id); err == nil {
			t.Fatalf("%q accepted", id)
		}
		if err := u.Rollback(context.Background(), id); err == nil {
			t.Fatalf("rollback %q accepted", id)
		}
	}
}

// Saving again after the upgrade keeps the first restore point: the rollback still
// goes back to the version that was saved, not to the new one.
func TestK3sSavingAgainKeepsTheFirstRestorePoint(t *testing.T) {
	u, f := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	_, err := u.Save(context.Background(), "r1")
	must(t, err)
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.34.2+k3s1"))
	rp, err := u.Save(context.Background(), "r1")
	must(t, err)
	if rp.Version != "v1.34.1+k3s1" {
		t.Fatalf("second save replaced the point: %+v", rp)
	}
	must(t, u.Rollback(context.Background(), "r1"))
	if v, _ := u.runningVersion(context.Background()); v != "v1.34.1+k3s1" {
		t.Fatalf("rollback went to %s", v)
	}
	// a half-written point (no version file) is made again
	must(t, os.Remove(filepath.Join(u.paths.RestoreDir, "r1", "version")))
	rp, err = u.Save(context.Background(), "r1")
	must(t, err)
	if rp.Version != "v1.34.1+k3s1" {
		t.Fatalf("%+v", rp)
	}
}

func TestK3sRollbackRefusesAChangedSavedBinary(t *testing.T) {
	u, f := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	_, err := u.Save(context.Background(), "r1")
	must(t, err)
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.34.2+k3s1"))
	must(t, os.WriteFile(filepath.Join(u.paths.RestoreDir, "r1", "k3s"), nil, 0o750)) // emptied, as after a power cut
	if err := u.Rollback(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err %v", err)
	}
	if v, _ := u.runningVersion(context.Background()); v != "v1.34.2+k3s1" {
		t.Fatalf("a damaged binary was put back: %s", v)
	}
}

func TestK3sUpgradeToAnOlderMinorIsRefused(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.35.0+k3s1")
	release(f, "v1.34.9+k3s1", "v1.34.9+k3s1")
	if err := u.Upgrade(context.Background(), "v1.34.9+k3s1"); err == nil || !strings.Contains(err.Error(), "older minor") {
		t.Fatalf("err %v", err)
	}
	if f.ran("restart") {
		t.Fatal("restarted")
	}
	// 1.9 is older than 1.10 (numbers, not text)
	u2, f2 := newUpgradeEnv(t, true, "v1.10.0+k3s1")
	release(f2, "v1.9.5+k3s1", "v1.9.5+k3s1")
	if err := u2.Upgrade(context.Background(), "v1.9.5+k3s1"); err == nil {
		t.Fatal("1.9 counted as newer than 1.10")
	}
}

// The binary keeps its permissions through an upgrade and a rollback: other users run kubectl from it.
func TestK3sBinaryKeepsItsMode(t *testing.T) {
	u, f := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	must(t, os.Chmod(u.paths.Binary, 0o755))
	_, err := u.Save(context.Background(), "r1")
	must(t, err)
	release(f, "v1.34.2+k3s1", "v1.34.2+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.34.2+k3s1"))
	mode := func() os.FileMode { st, err := os.Stat(u.paths.Binary); must(t, err); return st.Mode().Perm() }
	if m := mode(); m != 0o755 {
		t.Fatalf("after upgrade %v", m)
	}
	must(t, u.Rollback(context.Background(), "r1"))
	if m := mode(); m != 0o755 {
		t.Fatalf("after rollback %v", m)
	}
}

func TestK3sUpgradeThatSkipsAMinorIsRefused(t *testing.T) {
	u, f := newUpgradeEnv(t, true, "v1.34.1+k3s1")
	release(f, "v1.36.0+k3s1", "v1.36.0+k3s1")
	release(f, "v2.0.0+k3s1", "v2.0.0+k3s1")
	for _, v := range []string{"v1.36.0+k3s1", "v2.0.0+k3s1"} {
		if err := u.Upgrade(context.Background(), v); err == nil || !strings.Contains(err.Error(), "minor") {
			t.Fatalf("%s: %v", v, err)
		}
	}
	if f.ran("restart") {
		t.Fatal("restarted")
	}
	release(f, "v1.35.0+k3s1", "v1.35.0+k3s1")
	must(t, u.Upgrade(context.Background(), "v1.35.0+k3s1"))
}

func TestK3sOldRestorePointsAreCleanedUp(t *testing.T) {
	u, _ := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	base := time.Now().Add(-time.Hour)
	for i, id := range []string{"r1", "r2", "r3"} {
		_, err := u.Save(context.Background(), id)
		must(t, err)
		// order them by age: r1 oldest
		must(t, os.Chtimes(filepath.Join(u.paths.RestoreDir, id, "version"), base.Add(time.Duration(i)*time.Minute), base.Add(time.Duration(i)*time.Minute)))
	}
	_, err := u.Save(context.Background(), "r4")
	must(t, err)
	left, _ := os.ReadDir(u.paths.RestoreDir)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	// the new point and the newest older one stay
	if strings.Join(names, ",") != "r3,r4" {
		t.Fatalf("left %v", names)
	}
}

// A paused rollout's point is pinned: later saves by other rollouts leave it alone.
func TestK3sPinnedRestorePointSurvivesLaterSaves(t *testing.T) {
	u, _ := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	_, err := u.Save(context.Background(), "A")
	must(t, err)
	old := time.Now().Add(-3 * time.Hour)
	must(t, os.Chtimes(filepath.Join(u.paths.RestoreDir, "A", "version"), old, old))
	if _, err := u.Pin("A", "rollout:A"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Pin("A", "rollout:A"); err != nil { // safe to repeat
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	for i, id := range []string{"B", "C", "D"} {
		_, err := u.Save(context.Background(), id)
		must(t, err)
		must(t, os.Chtimes(filepath.Join(u.paths.RestoreDir, id, "version"), base.Add(time.Duration(i)*time.Minute), base.Add(time.Duration(i)*time.Minute)))
	}
	if _, err := os.Stat(filepath.Join(u.paths.RestoreDir, "A", "k3s")); err != nil {
		t.Fatalf("the pinned point was removed: %v", err)
	}
	names := restoreNames(t, u)
	if names != "A,C,D" { // pinned A, plus the newest unpinned two (D saved last, C before it)
		t.Fatalf("left %s", names)
	}
	// unpinned, it is cleaned up like the others by the next save
	if _, err := u.Unpin("A"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Unpin("A"); err != nil { // safe to repeat
		t.Fatal(err)
	}
	if _, err := u.Unpin("nothing"); err != nil {
		t.Fatalf("unpinning an unknown point: %v", err)
	}
	_, err = u.Save(context.Background(), "E")
	must(t, err)
	if names := restoreNames(t, u); strings.Contains(names, "A") {
		t.Fatalf("unpinned A stayed: %s", names)
	}
	// refusals
	if _, err := u.Pin("missing", "rollout:x"); err == nil {
		t.Fatal("pinned a point that does not exist")
	}
	for _, h := range []string{"", "a b", "../x", strings.Repeat("a", 129)} {
		if _, err := u.Pin("E", h); err == nil {
			t.Fatalf("holder %q accepted", h)
		}
	}
	if _, err := u.Pin("../x", "rollout:x"); err == nil {
		t.Fatal("bad id accepted")
	}
}

// A folder left half written by a crash is removed first and does not use up one of the two places.
func TestK3sHalfWrittenRestoreFolderIsRemovedAndNotCounted(t *testing.T) {
	u, _ := newUpgradeEnv(t, false, "v1.34.1+k3s1")
	_, err := u.Save(context.Background(), "old")
	must(t, err)
	half := filepath.Join(u.paths.RestoreDir, "half")
	must(t, os.MkdirAll(half, 0o700))
	must(t, os.WriteFile(filepath.Join(half, "k3s"), []byte("partial"), 0o700))
	_, err = u.Save(context.Background(), "new")
	must(t, err)
	if names := restoreNames(t, u); names != "new,old" {
		t.Fatalf("left %s", names)
	}
}

func restoreNames(t *testing.T, u *K3sUpgrader) string {
	t.Helper()
	left, err := os.ReadDir(u.paths.RestoreDir)
	must(t, err)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
}
