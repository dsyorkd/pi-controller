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

// k3sUpgrader swaps the K3s binary and keeps what it needs to swap it back. It
// never touches the unit file, flags or token, so the node comes back with the
// same settings it had.
type k3sUpgrader struct {
	paths  K3sUpgradePaths
	runner CommandRunner
	fetch  func(ctx context.Context, url string) (io.ReadCloser, error)
	arch   string
}

func newK3sUpgrader() *k3sUpgrader {
	return &k3sUpgrader{paths: DefaultK3sUpgradePaths(), runner: execRunner{}, fetch: httpFetch, arch: runtime.GOARCH}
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

func (u *k3sUpgrader) service() string {
	if _, err := os.Stat(u.paths.ServerUnit); err == nil {
		return "k3s"
	}
	return "k3s-agent"
}

func (u *k3sUpgrader) isServer() bool { return u.service() == "k3s" }

func (u *k3sUpgrader) runningVersion(ctx context.Context) (string, error) {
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
func (u *k3sUpgrader) Save(ctx context.Context, id string) (*K3sRestore, error) {
	if !restoreIDRe.MatchString(id) {
		return nil, fmt.Errorf("restore point name %q is not allowed", id)
	}
	ver, err := u.runningVersion(ctx)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(u.paths.RestoreDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("make restore dir: %w", err)
	}
	if err := copyFileAtomic(u.paths.Binary, filepath.Join(dir, "k3s"), 0o755); err != nil {
		return nil, fmt.Errorf("save the K3s binary: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte(ver+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("save the K3s version: %w", err)
	}
	rp := &K3sRestore{Version: ver}
	if !u.isServer() {
		return rp, nil
	}
	snap, err := u.snapshot(ctx, id, dir)
	if err != nil {
		return nil, err
	}
	rp.Snapshot = snap
	return rp, nil
}

func (u *k3sUpgrader) snapshot(ctx context.Context, id, dir string) (string, error) {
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

func (u *k3sUpgrader) binaryName() (string, error) {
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
func (u *k3sUpgrader) Upgrade(ctx context.Context, version string) error {
	if !k3sVersionRe.MatchString(version) {
		return fmt.Errorf("K3s version %q is not of the form v1.34.1+k3s1", version)
	}
	name, err := u.binaryName()
	if err != nil {
		return err
	}
	if cur, err := u.runningVersion(ctx); err == nil && cur == version {
		return nil // already there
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
	if err := errors.Join(cerr, tmp.Close()); err != nil {
		return fmt.Errorf("download K3s: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the downloaded K3s does not match its published checksum (%s, expected %s)", got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), u.paths.Binary); err != nil {
		return fmt.Errorf("install the new K3s: %w", err)
	}
	return u.restart(ctx)
}

func (u *k3sUpgrader) checksum(ctx context.Context, version, name string) (string, error) {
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

func (u *k3sUpgrader) restart(ctx context.Context) error {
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
func (u *k3sUpgrader) Rollback(ctx context.Context, id string) error {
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
	if err := copyFileAtomic(filepath.Join(dir, "k3s"), u.paths.Binary, 0o755); err != nil {
		return fmt.Errorf("put the saved K3s back: %w", err)
	}
	return u.restart(ctx)
}

// copyFileAtomic copies src to dst through a temporary file in dst's directory.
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
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
