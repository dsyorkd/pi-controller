package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// K3sUpgradePaths are the places the K3s upgrade reads and writes. They are fields
// so tests can use a temporary directory.
type K3sUpgradePaths struct {
	K3sPaths
	RestoreDir   string // one directory per rollout below this
	DataDir      string // K3s data dir (datastore lives below it)
	DownloadBase string // releases URL, no trailing slash
}

// DefaultK3sUpgradePaths returns the usual locations.
func DefaultK3sUpgradePaths() K3sUpgradePaths {
	return K3sUpgradePaths{
		K3sPaths:     DefaultK3sPaths(),
		RestoreDir:   "/var/lib/pi-controller/rollback/k3s",
		DataDir:      "/var/lib/rancher/k3s",
		DownloadBase: "https://github.com/k3s-io/k3s/releases/download",
	}
}

var (
	k3sVersionRe  = regexp.MustCompile(`^v\d+\.\d+\.\d+\+k3s\d+$`)
	restoreIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	k3sVersionOut = regexp.MustCompile(`v\d+\.\d+\.\d+\+k3s\d+`)
)

// K3sRestore says what was saved before a K3s upgrade.
type K3sRestore struct {
	Version  string // K3s version that was running
	Snapshot string // etcd snapshot name, or the saved SQLite file; "" when none was taken
}

// K3sUpgrader swaps the K3s binary and keeps what it needs to swap it back. It
// never touches the unit file, flags or token, so the node comes back with the
// same settings it had.
type K3sUpgrader struct {
	paths  K3sUpgradePaths
	runner CommandRunner
	fetch  K3sFetch
	arch   string
	// free reports the bytes a normal user can still write under a path; nil means ask the file system.
	free func(path string) (uint64, error)
}

// K3sFetch downloads a URL for the upgrade.
type K3sFetch func(ctx context.Context, url string) (io.ReadCloser, error)

func newK3sUpgrader() *K3sUpgrader {
	return NewK3sUpgrader(DefaultK3sUpgradePaths(), execRunner{}, httpFetch, runtime.GOARCH)
}

// NewK3sUpgrader builds an upgrader on other paths, another way of running commands
// and downloading. The agent uses the defaults; the three-server proof in CI uses it
// to drive K3s servers that run in containers.
func NewK3sUpgrader(paths K3sUpgradePaths, runner CommandRunner, fetch K3sFetch, arch string) *K3sUpgrader {
	return &K3sUpgrader{paths: paths, runner: runner, fetch: fetch, arch: arch}
}

func httpFetch(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

func (u *K3sUpgrader) service() string {
	if _, err := os.Stat(u.paths.ServerUnit); err == nil {
		return "k3s"
	}
	return "k3s-agent"
}

func (u *K3sUpgrader) isServer() bool { return u.service() == "k3s" }

func (u *K3sUpgrader) runningVersion(ctx context.Context) (string, error) {
	out, err := u.runner.Run(ctx, nil, u.paths.Binary, "--version")
	if err != nil {
		return "", fmt.Errorf("k3s --version: %w", err)
	}
	v := k3sVersionOut.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("cannot read the K3s version from %q", tail(string(out)))
	}
	return v, nil
}

// Save copies the K3s binary and, on a server, takes a datastore snapshot. It is
// safe to run twice for the same rollout.
func (u *K3sUpgrader) Save(ctx context.Context, id string) (*K3sRestore, error) {
	if !restoreIDRe.MatchString(id) {
		return nil, fmt.Errorf("restore point name %q is not allowed", id)
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	// A restore point that is complete is kept as it is: saving again after the
	// upgrade must not replace the old binary with the new one.
	if rp, ok := u.existing(dir); ok {
		return rp, nil
	}
	ver, err := u.runningVersion(ctx)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("make restore dir: %w", err)
	}
	mode, err := fileMode(u.paths.Binary)
	if err != nil {
		return nil, err
	}
	if err := copyFileAtomic(u.paths.Binary, filepath.Join(dir, "k3s"), mode); err != nil {
		return nil, fmt.Errorf("save the K3s binary: %w", err)
	}
	sum, err := k3sFileSum(filepath.Join(dir, "k3s"))
	if err != nil {
		return nil, fmt.Errorf("hash the saved K3s binary: %w", err)
	}
	rp := &K3sRestore{Version: ver}
	if u.isServer() {
		if rp.Snapshot, err = u.snapshot(ctx, id, dir); err != nil {
			return nil, err
		}
	}
	files := []struct{ name, val string }{{"sha256", sum}, {"snapshot", rp.Snapshot}}
	if rp.Snapshot != "" {
		// What the snapshot looked like when it was taken: a restore checks it before it moves anything.
		ssum, err := u.snapshotSum(dir, id, rp.Snapshot)
		if err != nil {
			return nil, err
		}
		files = append(files, struct{ name, val string }{snapshotSumFile, ssum})
	}
	// The version file comes last: a restore point without it was never finished.
	files = append(files, struct{ name, val string }{"version", ver})
	for _, f := range files {
		if err := writeFileSynced(filepath.Join(dir, f.name), []byte(f.val+"\n")); err != nil {
			return nil, fmt.Errorf("save the restore point: %w", err)
		}
	}
	u.prune(id)
	return rp, nil
}

// keepK3sRestorePoints is how many unpinned restore points stay on a node, the one
// just saved included. Pinned points are not counted and never removed.
const keepK3sRestorePoints = 2

// prune cleans up after a save. First every half-written folder (no version file
// means the save never finished; saves run one at a time, so it is not in use) goes,
// and does not count. Then, of the finished and unpinned points, the newest
// keepK3sRestorePoints stay, the one just saved among them. Pinned points are never
// touched. Errors are ignored: a point left behind costs disk, not safety.
func (u *K3sUpgrader) prune(current string) {
	entries, err := os.ReadDir(u.paths.RestoreDir)
	if err != nil {
		return
	}
	type pt struct {
		name string
		mod  time.Time
	}
	var pts []pt
	for _, e := range entries {
		if !e.IsDir() || !restoreIDRe.MatchString(e.Name()) || e.Name() == current {
			continue
		}
		dir := filepath.Join(u.paths.RestoreDir, e.Name())
		if _, ok := u.existing(dir); !ok {
			_ = os.RemoveAll(dir)
			continue
		}
		if u.pinnedBy(dir) != "" {
			continue
		}
		// Age is when the point was finished (its version file), not when the folder last changed.
		info, err := os.Stat(filepath.Join(dir, "version"))
		if err != nil {
			continue
		}
		pts = append(pts, pt{e.Name(), info.ModTime()})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].mod.After(pts[j].mod) })
	for i := keepK3sRestorePoints - 1; i < len(pts); i++ {
		_ = os.RemoveAll(filepath.Join(u.paths.RestoreDir, pts[i].name))
	}
}

func (u *K3sUpgrader) pinnedBy(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "pinned"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

var holderRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)

// Pin keeps a finished restore point from being cleaned up. Repeating it is safe.
func (u *K3sUpgrader) Pin(id, holder string) (*K3sRestore, error) {
	if !restoreIDRe.MatchString(id) {
		return nil, fmt.Errorf("restore point name %q is not allowed", id)
	}
	if !holderRe.MatchString(holder) {
		return nil, fmt.Errorf("holder %q is not allowed", holder)
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	rp, ok := u.existing(dir)
	if !ok {
		return nil, fmt.Errorf("no finished K3s restore point %q to pin", id)
	}
	if err := writeFileSynced(filepath.Join(dir, "pinned"), []byte(holder+"\n")); err != nil {
		return nil, fmt.Errorf("pin the restore point: %w", err)
	}
	return rp, nil
}

// Unpin lets a restore point be cleaned up again. A point that is not there or not pinned is fine.
func (u *K3sUpgrader) Unpin(id string) (*K3sRestore, error) {
	if !restoreIDRe.MatchString(id) {
		return nil, fmt.Errorf("restore point name %q is not allowed", id)
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	if err := os.Remove(filepath.Join(dir, "pinned")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("unpin the restore point: %w", err)
	}
	rp, ok := u.existing(dir)
	if !ok {
		return &K3sRestore{}, nil
	}
	return rp, nil
}

// existing returns a finished restore point in dir.
func (u *K3sUpgrader) existing(dir string) (*K3sRestore, bool) {
	ver, err := os.ReadFile(filepath.Join(dir, "version"))
	if err != nil {
		return nil, false
	}
	snap, _ := os.ReadFile(filepath.Join(dir, "snapshot"))
	return &K3sRestore{Version: strings.TrimSpace(string(ver)), Snapshot: strings.TrimSpace(string(snap))}, true
}

func (u *K3sUpgrader) snapshot(ctx context.Context, id, dir string) (string, error) {
	db := filepath.Join(u.paths.DataDir, "server", "db")
	if st, err := os.Stat(filepath.Join(db, "etcd")); err == nil && st.IsDir() {
		name := "pc-" + id
		if out, err := u.runner.Run(ctx, nil, u.paths.Binary, "etcd-snapshot", "save", "--name", name); err != nil {
			return "", fmt.Errorf("etcd snapshot failed: %w: %s", err, tail(string(out)))
		}
		return name, nil
	}
	state := filepath.Join(db, "state.db")
	if _, err := os.Stat(state); err != nil {
		return "", nil // no datastore of ours to save
	}
	// SQLite: a copy of a running database may be torn, so stop the service for the copy.
	if out, err := u.runner.Run(ctx, nil, "systemctl", "stop", "k3s"); err != nil {
		return "", fmt.Errorf("stop k3s for the datastore copy: %w: %s", err, tail(string(out)))
	}
	cerr := copyFileAtomic(state, filepath.Join(dir, "state.db"), 0o600)
	if out, err := u.runner.Run(context.WithoutCancel(ctx), nil, "systemctl", "start", "k3s"); err != nil {
		return "", fmt.Errorf("start k3s after the datastore copy: %w: %s", err, tail(string(out)))
	}
	if cerr != nil {
		return "", fmt.Errorf("copy the datastore: %w", cerr)
	}
	return "state.db", nil
}

func (u *K3sUpgrader) binaryName() (string, error) {
	switch u.arch {
	case "amd64":
		return "k3s", nil
	case "arm64":
		return "k3s-arm64", nil
	case "arm":
		return "k3s-armhf", nil
	}
	return "", fmt.Errorf("no K3s release for %s", u.arch)
}

// Upgrade downloads the K3s release, checks its sha256 against the release's own
// list, replaces the binary in one rename and restarts the service.
func (u *K3sUpgrader) Upgrade(ctx context.Context, version string) error {
	if !k3sVersionRe.MatchString(version) {
		return fmt.Errorf("K3s version %q is not of the form v1.34.1+k3s1", version)
	}
	name, err := u.binaryName()
	if err != nil {
		return err
	}
	if cur, err := u.runningVersion(ctx); err == nil {
		if cur == version {
			return nil // already there
		}
		if skipsMinorVersion(cur, version) {
			return fmt.Errorf("K3s %s skips a minor version after the running %s: K3s upgrades one minor at a time", version, cur)
		}
		if minorLess(version, cur) {
			return fmt.Errorf("K3s %s is an older minor version than the running %s: K3s does not support going back, and the datastore may already have changed", version, cur)
		}
	}
	mode, err := fileMode(u.paths.Binary)
	if err != nil {
		return err
	}
	want, err := u.checksum(ctx, version, name)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(u.paths.Binary), ".k3s-new-*")
	if err != nil {
		return fmt.Errorf("download target: %w", err)
	}
	defer os.Remove(tmp.Name())
	body, err := u.fetch(ctx, u.paths.DownloadBase+"/"+version+"/"+name)
	if err != nil {
		tmp.Close()
		return err
	}
	h := sha256.New()
	_, cerr := io.Copy(io.MultiWriter(tmp, h), body)
	body.Close()
	if cerr == nil {
		cerr = tmp.Sync()
	}
	if err := errors.Join(cerr, tmp.Close()); err != nil {
		return fmt.Errorf("download K3s: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the downloaded K3s does not match its published checksum (%s, expected %s)", got, want)
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), u.paths.Binary); err != nil {
		return fmt.Errorf("install the new K3s: %w", err)
	}
	if err := syncDir(filepath.Dir(u.paths.Binary)); err != nil {
		return fmt.Errorf("flush the new K3s to disk: %w", err)
	}
	return u.restart(ctx)
}

func (u *K3sUpgrader) checksum(ctx context.Context, version, name string) (string, error) {
	list := map[string]string{"k3s": "sha256sum-amd64.txt", "k3s-arm64": "sha256sum-arm64.txt", "k3s-armhf": "sha256sum-arm.txt"}[name]
	body, err := u.fetch(ctx, u.paths.DownloadBase+"/"+version+"/"+list)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read the checksum list: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum for %s in the release's list", name)
}

func (u *K3sUpgrader) restart(ctx context.Context) error {
	if out, err := u.runner.Run(ctx, nil, "systemctl", "restart", u.service()); err != nil {
		return fmt.Errorf("restart %s: %w: %s", u.service(), err, tail(string(out)))
	}
	return nil
}

func minorOf(v string) string {
	p := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(p) < 2 {
		return v
	}
	return p[0] + "." + p[1]
}

// Rollback puts the saved binary back and restarts. Going back across a minor
// version also needs the datastore restored: that is refused here.
func (u *K3sUpgrader) Rollback(ctx context.Context, id string) error {
	if !restoreIDRe.MatchString(id) {
		return fmt.Errorf("restore point name %q is not allowed", id)
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	saved, err := os.ReadFile(filepath.Join(dir, "version"))
	if err != nil {
		return fmt.Errorf("no saved K3s for %q: %w", id, err)
	}
	was := strings.TrimSpace(string(saved))
	cur, err := u.runningVersion(ctx)
	if err != nil {
		return err
	}
	if cur == was {
		return nil // already back
	}
	if minorOf(cur) != minorOf(was) {
		return fmt.Errorf("going back from %s to %s crosses a minor version: the datastore has to be restored too, and that is not done automatically", cur, was)
	}
	if err := verifySaved(dir); err != nil {
		return err
	}
	mode, err := fileMode(u.paths.Binary)
	if err != nil {
		return err
	}
	if err := copyFileAtomic(filepath.Join(dir, "k3s"), u.paths.Binary, mode); err != nil {
		return fmt.Errorf("put the saved K3s back: %w", err)
	}
	return u.restart(ctx)
}

// skipsMinorVersion is true for a jump of more than one minor, or a new major.
func skipsMinorVersion(from, to string) bool {
	a, b := majorMinor(from), majorMinor(to)
	return b[0] != a[0] && b[0] > a[0] || (b[0] == a[0] && b[1]-a[1] > 1)
}

// minorLess reports whether a is an older major.minor than b.
func minorLess(a, b string) bool {
	pa, pb := majorMinor(a), majorMinor(b)
	return pa[0] < pb[0] || (pa[0] == pb[0] && pa[1] < pb[1])
}

func majorMinor(v string) [2]int {
	var out [2]int
	p := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	for i := 0; i < 2 && i < len(p); i++ {
		n, err := strconv.Atoi(p[i])
		if err == nil {
			out[i] = n
		}
	}
	return out
}

// fileMode is the permission bits of the installed binary, so the new one keeps them
// (kubectl on a node is the same binary and non-root users run it).
func fileMode(path string) (os.FileMode, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return st.Mode().Perm(), nil
}

func k3sFileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifySaved checks the saved binary against the hash taken when it was saved.
func verifySaved(dir string) error {
	want, err := os.ReadFile(filepath.Join(dir, "sha256"))
	if err != nil {
		return fmt.Errorf("the saved K3s has no checksum: %w", err)
	}
	got, err := k3sFileSum(filepath.Join(dir, "k3s"))
	if err != nil {
		return fmt.Errorf("read the saved K3s: %w", err)
	}
	if got != strings.TrimSpace(string(want)) {
		return errors.New("the saved K3s binary does not match the checksum taken when it was saved: not putting it back")
	}
	return nil
}

func writeFileSynced(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".w-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// copyFileAtomic copies src to dst through a temporary file in dst's directory.
// The data is flushed before the rename and the directory after it, so a power cut
// leaves the old file or the whole new one, never an empty one.
func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".copy-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dst))
}
