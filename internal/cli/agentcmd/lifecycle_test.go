package agentcmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubController records what a node's pi tells it.
type stubController struct {
	mu        sync.Mutex
	calls     []string
	uninstall int // HTTP status for POST /agent/uninstall; 0 means 200
	duration  string
	badAuth   bool
	srv       *httptest.Server
	newBinary string
	digest    string  // sent as the X-Pi-Sha256 header when not empty
	badDigest *string // when set, sent as the header whatever it holds, even if empty
}

func newStubController(t *testing.T) *stubController {
	t.Helper()
	f := &stubController{newBinary: "NEW BINARY"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/api/v1/agent/") &&
			(r.Header.Get("Authorization") != "Bearer secret-token" || r.Header.Get("X-Pi-Node") != "pi-04") {
			f.badAuth = true
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/agent/maintenance":
			var body struct{ Duration string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.duration = body.Duration
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/agent/uninstall" && f.uninstall != 0:
			w.WriteHeader(f.uninstall)
			_, _ = io.WriteString(w, `{"message":"node is a server of an active cluster"}`)
			return
		case strings.HasPrefix(r.URL.Path, "/download/"):
			if f.digest != "" {
				w.Header().Set(digestHeader, f.digest)
			}
			if f.badDigest != nil {
				w.Header().Set(digestHeader, *f.badDigest)
			}
			_, _ = io.WriteString(w, f.newBinary)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *stubController) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// node lays out a joined node under a temporary root, the way install.sh does.
type testNode struct {
	root, exe, dataDir string
	sys                *system
	ran                []string
	failRun            string
}

func newTestNode(t *testing.T, cp *stubController) *testNode {
	t.Helper()
	n := &testNode{root: t.TempDir()}
	n.exe = filepath.Join(n.root, "usr/local/bin/pi")
	n.dataDir = filepath.Join(n.root, "var/lib/pi")
	for _, d := range []string{filepath.Dir(n.exe), n.dataDir, filepath.Join(n.root, "etc/pi"), filepath.Join(n.root, "etc/systemd/system")} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(n.exe, []byte("OLD BINARY"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/systemd/system", serviceName), []byte("[Unit]"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/pi/pi.yaml"),
		[]byte("role: client\nagent_server:\n  auth_token_file: \""+filepath.Join(n.dataDir, "agent.token")+"\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(n.dataDir, "agent.token"), []byte("secret-token\n"), 0o600))
	require.NoError(t, saveControllerLink(filepath.Join(n.dataDir, "agent.token"), controllerLink{URL: cp.srv.URL, Insecure: true, Node: "pi-04"}))

	n.sys = realSystem()
	n.sys.root = n.root
	n.sys.stdout = io.Discard
	n.sys.exePath = func() (string, error) { return n.exe, nil }
	n.sys.run = func(name string, args ...string) error {
		call := strings.TrimSpace(name + " " + strings.Join(args, " "))
		n.ran = append(n.ran, call)
		if n.failRun != "" && strings.Contains(call, n.failRun) {
			return assert.AnError
		}
		return nil
	}
	return n
}

func (n *testNode) flags() *lifecycleFlags { return &lifecycleFlags{dataDir: n.dataDir} }

func (n *testNode) api(t *testing.T) *controllerAPI {
	t.Helper()
	api, err := n.flags().api(5 * time.Second)
	require.NoError(t, err)
	return api
}

func (n *testNode) ranCall(prefix string) bool {
	for _, c := range n.ran {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func TestJoinLinkRoundTrip(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	api := n.api(t)
	assert.Equal(t, "pi-04", api.node)
	assert.Equal(t, "secret-token", api.token)
	assert.Equal(t, cp.srv.URL, api.base)

	info, err := os.Stat(filepath.Join(n.dataDir, linkFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	_, err = (&lifecycleFlags{dataDir: t.TempDir()}).api(time.Second)
	require.Error(t, err, "a node that never joined has no link")
}

func TestUpgrade_ReplacesBinaryInsideUpgradeMode(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)

	require.NoError(t, runUpgrade(n.sys, n.api(t), 20*time.Minute, "", false))

	got, err := os.ReadFile(n.exe)
	require.NoError(t, err)
	assert.Equal(t, "NEW BINARY", string(got))
	assert.NoFileExists(t, n.exe+".new")
	assert.False(t, cp.badAuth)
	assert.Equal(t, "20m0s", cp.duration)
	// Upgrade mode brackets the swap: on first, off last.
	require.GreaterOrEqual(t, len(cp.calls), 3)
	assert.Equal(t, "POST /api/v1/agent/maintenance", cp.calls[0])
	assert.Equal(t, "DELETE /api/v1/agent/maintenance", cp.calls[len(cp.calls)-1])
	assert.True(t, n.ranCall("systemctl restart "+serviceName))
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestUpgrade_ChecksTheDigestTheControlPlaneGives(t *testing.T) {
	cp := newStubController(t)
	cp.digest = sha256Hex("NEW BINARY")
	n := newTestNode(t, cp)
	var out strings.Builder
	n.sys.stdout = &out

	require.NoError(t, runUpgrade(n.sys, n.api(t), 20*time.Minute, "", false))
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "NEW BINARY", string(got))
	assert.NotContains(t, out.String(), "no checksum")
}

func TestUpgrade_DamagedDownloadReplacesNothing(t *testing.T) {
	cp := newStubController(t)
	cp.digest = sha256Hex("THE BINARY THE CONTROL PLANE MEANT TO SEND")
	n := newTestNode(t, cp)

	err := runUpgrade(n.sys, n.api(t), 20*time.Minute, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match the checksum")
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "OLD BINARY", string(got))
	assert.NoFileExists(t, n.exe+".new")
	assert.False(t, n.ranCall("systemctl restart"))
}

func TestUpgrade_AnEmptyOrMalformedDigestIsRefusedNotTreatedAsNone(t *testing.T) {
	for name, header := range map[string]string{"empty": "", "short": "abc123", "not hex": strings.Repeat("z", 64)} {
		t.Run(name, func(t *testing.T) {
			cp := newStubController(t)
			cp.badDigest = &header
			n := newTestNode(t, cp)
			var out strings.Builder
			n.sys.stdout = &out

			err := runUpgrade(n.sys, n.api(t), 20*time.Minute, "", false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "is not a SHA-256")
			got, _ := os.ReadFile(n.exe)
			assert.Equal(t, "OLD BINARY", string(got))
			assert.NoFileExists(t, n.exe+".new")
			assert.NotContains(t, out.String(), "no checksum", "it is not the older-controller case")
		})
	}
}

func TestUpgrade_OlderControlPlaneWithoutADigestStillUpgradesWithAWarning(t *testing.T) {
	cp := newStubController(t) // sends no checksum, like a control plane from before this change
	n := newTestNode(t, cp)
	var out strings.Builder
	n.sys.stdout = &out

	require.NoError(t, runUpgrade(n.sys, n.api(t), 20*time.Minute, "", false))
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "NEW BINARY", string(got))
	assert.Contains(t, out.String(), "no checksum")
}

func TestUpgrade_FromLocalFile(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	local := filepath.Join(t.TempDir(), "pi-new")
	require.NoError(t, os.WriteFile(local, []byte("LOCAL"), 0o755))

	require.NoError(t, runUpgrade(n.sys, n.api(t), time.Minute*15, local, false))
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "LOCAL", string(got))
	for _, c := range cp.calls {
		assert.NotContains(t, c, "/download/")
	}
}

func TestUpgrade_BrokenBinaryLeavesTheOldOneAndUpgradeModeOn(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	n.failRun = ".new version"

	err := runUpgrade(n.sys, n.api(t), 15*time.Minute, "", false)
	require.Error(t, err)
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "OLD BINARY", string(got), "the running binary is untouched")
	assert.False(t, cp.called("DELETE /api/v1/agent/maintenance"), "upgrade mode times out on its own")
	assert.False(t, n.ranCall("systemctl restart"))
}

func TestUpgrade_NoRestartLeavesEndingToTheUser(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, runUpgrade(n.sys, n.api(t), 15*time.Minute, "", true))
	assert.False(t, n.ranCall("systemctl restart"))
	assert.False(t, cp.called("DELETE /api/v1/agent/maintenance"))
}

func TestUpgrade_ControlPlaneRefusingStopsBeforeTouchingAnything(t *testing.T) {
	n := newTestNode(t, newStubController(t))
	api := n.api(t)
	api.token = "wrong"
	err := runUpgrade(n.sys, api, 15*time.Minute, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	got, _ := os.ReadFile(n.exe)
	assert.Equal(t, "OLD BINARY", string(got))
}

func TestUninstall_RemovesTheNodeThenThisMachine(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)

	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, false))

	assert.True(t, cp.called("POST /api/v1/agent/uninstall"))
	assert.NoFileExists(t, n.exe)
	assert.NoDirExists(t, n.dataDir)
	assert.NoDirExists(t, filepath.Join(n.root, "etc/pi"))
	assert.NoFileExists(t, filepath.Join(n.root, "etc/systemd/system", serviceName))
	assert.True(t, n.ranCall("systemctl disable --now "+serviceName))
}

func TestUninstall_RefusedByControlPlaneChangesNothingLocally(t *testing.T) {
	cp := newStubController(t)
	cp.uninstall = http.StatusConflict
	n := newTestNode(t, cp)

	err := runUninstall(n.sys, n.api(t), n.flags(), false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "active cluster")
	assert.Contains(t, err.Error(), "--offline")
	assert.FileExists(t, n.exe)
	assert.DirExists(t, n.dataDir)
	assert.False(t, n.ranCall("systemctl disable"))
}

func TestUninstall_OfflineSkipsTheControlPlaneAndRemovesK3sLocally(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.MkdirAll(filepath.Join(n.root, "usr/local/bin"), 0o755))
	script := filepath.Join(n.root, "usr/local/bin/k3s-agent-uninstall.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755))

	require.NoError(t, runUninstall(n.sys, nil, n.flags(), true, false))

	assert.Empty(t, cp.calls)
	assert.True(t, n.ranCall("sh "+script))
	assert.NoFileExists(t, n.exe)
	assert.DirExists(t, n.dataDir, "--keep-data")
}

func TestConfirm(t *testing.T) {
	for in, want := range map[string]bool{"y\n": true, "YES\n": true, "n\n": false, "\n": false, "": false} {
		assert.Equal(t, want, confirm(strings.NewReader(in), io.Discard), in)
	}
}

func TestUninstall_OnlyDeletesFilesPiCreated(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	other := filepath.Join(n.dataDir, "someone-elses.conf")
	require.NoError(t, os.WriteFile(other, []byte("keep me"), 0o644))

	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, false))

	assert.FileExists(t, other, "a file pi did not create is not deleted")
	assert.NoFileExists(t, filepath.Join(n.dataDir, "agent.token"))
	assert.NoFileExists(t, filepath.Join(n.dataDir, linkFileName))
}

func TestUninstall_TokenFileInASharedDirectoryDoesNotTakeTheDirectory(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	// A token file path such as /etc/agent.token must not delete /etc.
	shared := filepath.Join(n.root, "etc/shared")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	precious := filepath.Join(shared, "precious")
	require.NoError(t, os.WriteFile(precious, []byte("x"), 0o644))
	files := agentFiles{dir: shared, tokenFile: filepath.Join(shared, "agent.token")}
	require.NoError(t, removeAgentData(n.sys, files.dir, files.tokenFile))
	assert.FileExists(t, precious)
}

func TestUninstall_RefusesWhenTheServerIsInstalled(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/systemd/system", serverServiceName), []byte("[Unit]"), 0o644))
	db := filepath.Join(n.dataDir, "pi-controller.db")
	require.NoError(t, os.WriteFile(db, []byte("data"), 0o600))

	err := runUninstall(n.sys, n.api(t), n.flags(), false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--remove-server")
	assert.FileExists(t, db)
	assert.FileExists(t, n.exe)
	assert.False(t, cp.called("POST /api/v1/agent/uninstall"), "nothing was done before refusing")
}

func TestUninstall_RemoveServerFlagRemovesTheServerAndItsData(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	unit := filepath.Join(n.root, "etc/systemd/system", serverServiceName)
	require.NoError(t, os.WriteFile(unit, []byte("[Unit]"), 0o644))
	// The server's data lives where the agent's does; the test node's is under n.root.
	require.NoError(t, os.MkdirAll(filepath.Join(n.root, serverDataDir), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(n.root, serverDataDir, "pi-controller.db"), []byte("data"), 0o600))

	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, true))

	assert.NoFileExists(t, unit)
	assert.True(t, n.ranCall("systemctl disable --now "+serverServiceName))
	assert.NoFileExists(t, filepath.Join(n.root, serverDataDir, "pi-controller.db"))
}

func TestUninstall_RemoveServerFollowsTheConfiguredLocations(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/systemd/system", serverServiceName), []byte("[Unit]"), 0o644))
	elsewhere := filepath.Join(n.root, "srv/pi")
	tls := filepath.Join(n.root, "srv/pi-tls")
	require.NoError(t, os.MkdirAll(tls, 0o700))
	require.NoError(t, os.MkdirAll(elsewhere, 0o700))
	db := filepath.Join(elsewhere, "pi.db")
	for _, f := range []string{db, db + "-wal", filepath.Join(tls, "ca.pem"), filepath.Join(tls, "node.pem"), filepath.Join(tls, "node.key")} {
		require.NoError(t, os.WriteFile(f, []byte("secret"), 0o600))
	}
	cfg := "role: server\napp:\n  data_dir: " + elsewhere + "\ndatabase:\n  path: " + db + "\nfleet:\n  replication:\n    tls_dir: " + tls + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/pi/pi.yaml"), []byte(cfg), 0o644))

	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, true))

	assert.NoFileExists(t, db)
	assert.NoFileExists(t, db+"-wal")
	assert.FileExists(t, filepath.Join(tls, "node.key"), "a TLS directory set in the config may hold the user's own certificate")
}

func TestUninstall_RemoveServerWithUnreadableConfigDeletesNothing(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	unit := filepath.Join(n.root, "etc/systemd/system", serverServiceName)
	require.NoError(t, os.WriteFile(unit, []byte("[Unit]"), 0o644))
	db := filepath.Join(n.dataDir, "pi-controller.db")
	require.NoError(t, os.WriteFile(db, []byte("data"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/pi/pi.yaml"), []byte("app: [not: valid"), 0o644))

	err := runUninstall(n.sys, n.api(t), n.flags(), false, true)
	require.Error(t, err)
	assert.FileExists(t, db, "nothing is deleted when the server's data cannot be located")
	assert.FileExists(t, unit, "the unit stays, so the command can be retried")
	assert.FileExists(t, n.exe)
}

func TestWithin(t *testing.T) {
	assert.True(t, within("/var/lib/pi", "/var/lib/pi"))
	assert.True(t, within("/var/lib/pi/raft", "/var/lib/pi"))
	assert.False(t, within("/var/lib/pi-other", "/var/lib/pi"), "a path that only shares a prefix is outside")
	assert.False(t, within("/var/lib", "/var/lib/pi"))
}

func TestUninstall_RemoveServerDeletesKnownSecretsInTheConfiguredDataDir(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/systemd/system", serverServiceName), []byte("[Unit]"), 0o644))
	data := filepath.Join(n.root, "srv/pi")
	files := []string{"ca/ca.key", "ca/ca.crt", "jwt.secret", "initial-admin-password", "tls/ui.key", "tls/ui.pending.key",
		"agent/agent-tls.key", "ca.pre-fleet-20261224T000000Z/ca.key", "backups/pre-fleet-x.db", "pi-controller.db", "pi-controller.db.before-wal", "raft-tls/node.key"}
	for _, f := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(data, f)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(data, f), []byte("secret"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(data, "mine.txt"), []byte("x"), 0o600))
	cfg := "role: server\napp:\n  data_dir: " + data + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/pi/pi.yaml"), []byte(cfg), 0o644))

	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, true))

	for _, f := range files {
		assert.NoFileExists(t, filepath.Join(data, f), f)
	}
	assert.FileExists(t, filepath.Join(data, "mine.txt"), "an unknown file is left")
}

func TestUninstall_SecondRunHasNothingToDo(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	assert.False(t, nothingInstalled(n.sys, n.flags()))
	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, false))
	n.sys.hasUnit = func() bool { return false }
	assert.True(t, nothingInstalled(n.sys, n.flags()))
}

func TestUninstall_RemovesTheAgentJobLogs(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	jobs := filepath.Join(n.root, agentJobsDir)
	require.NoError(t, os.MkdirAll(jobs, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(jobs, "j1.log"), []byte("log"), 0o600))
	require.NoError(t, runUninstall(n.sys, n.api(t), n.flags(), false, false))
	assert.NoDirExists(t, jobs)
}

func TestUninstall_RemoveServerOnASymlinkedDataDirectoryDeletesNothingInTheTarget(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/systemd/system", serverServiceName), []byte("[Unit]"), 0o644))
	require.NoError(t, os.RemoveAll(n.dataDir))
	real := filepath.Join(n.root, "mnt/bigdisk")
	files := []string{"pi-controller.db", "jwt.secret", "ca/ca.key", "raft/raft.db", "tls/mine.pem", "pi/pi-controller.db", "pi/jwt.secret", "photos/me.jpg", "custom.db"}
	for _, f := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(real, f)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(real, f), []byte("x"), 0o600))
	}
	require.NoError(t, os.Symlink(real, n.dataDir))
	cfg := "role: server\napp:\n  data_dir: " + filepath.Join(real, "pi") + "\ndatabase:\n  path: " + filepath.Join(real, "custom.db") +
		"\nfleet:\n  replication:\n    data_dir: " + filepath.Join(real, "raft") + "\n    tls_dir: " + filepath.Join(real, "tls") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(n.root, "etc/pi/pi.yaml"), []byte(cfg), 0o644))
	var out bytes.Buffer
	n.sys.stdout = &out

	require.NoError(t, removeServerData(n.sys))

	for _, f := range files {
		assert.FileExists(t, filepath.Join(real, f), "%s must survive: the target may be shared", f)
	}
	_, err := os.Lstat(n.dataDir)
	assert.True(t, os.IsNotExist(err), "the link itself is gone")
	for _, want := range []string{real, filepath.Join(real, "pi"), filepath.Join(real, "custom.db"), filepath.Join(real, "raft")} {
		assert.Contains(t, out.String(), "Left in place: "+want, "the output names "+want)
	}
}

func TestUninstall_RemoveServerWithADanglingDataLinkDeletesNothing(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	require.NoError(t, os.RemoveAll(n.dataDir))
	require.NoError(t, os.Symlink(filepath.Join(n.root, "mnt/gone"), n.dataDir))

	err := removeServerData(n.sys)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was deleted")
	_, lerr := os.Lstat(n.dataDir)
	assert.NoError(t, lerr, "the link is kept")
}

func TestNothingInstalledSeesLeftoverData(t *testing.T) {
	cp := newStubController(t)
	n := newTestNode(t, cp)
	n.sys.hasUnit = func() bool { return false }
	require.NoError(t, os.RemoveAll(filepath.Join(n.root, "etc/pi")))
	require.NoError(t, os.RemoveAll(n.exe))
	require.NoError(t, os.RemoveAll(filepath.Join(n.root, "etc/systemd")))
	assert.False(t, nothingInstalled(n.sys, n.flags()), "the data directory is still there")
	require.NoError(t, os.RemoveAll(n.dataDir))
	assert.True(t, nothingInstalled(n.sys, n.flags()))
}
