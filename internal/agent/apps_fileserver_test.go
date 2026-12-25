package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// shareRootsIn makes a temporary folder the only place a chosen folder may be, for the test.
func shareRootsIn(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	old := shareRoots
	shareRoots = []string{root}
	t.Cleanup(func() { shareRoots = old })
	return root
}

func fileServerRequest(settings map[string]string) *pb.DeployAppRequest {
	if settings["password"] == "" {
		settings["password"] = "sh4re-pass"
	}
	return &pb.DeployAppRequest{App: "fileserver", Settings: settings}
}

func TestFileServerDefaultsShareOnlyItsOwnFolder(t *testing.T) {
	shareRootsIn(t)
	d := &dockerState{hasDocker: true}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	require.NoError(t, m.Deploy(fileServerRequest(map[string]string{"password": `pa$$w0rd"x\y`})))
	m.Wait()

	var run runCall
	for _, c := range runner.calls {
		if c.name == "docker" && c.args[0] == "run" {
			run = c
		}
	}
	require.NotEmpty(t, run.args)
	joined := strings.Join(run.args, " ")
	own := filepath.Join(m.dataDir, "fileserver-files")
	assert.Contains(t, joined, "-p 192.168.4.20:445:445/tcp", "listens on the node's own address, not every interface")
	assert.Contains(t, joined, "-v "+own+":/samba/files")
	assert.Contains(t, joined, "-v "+filepath.Join(m.dataDir, "fileserver", "state")+":/data")
	assert.Equal(t, 2, strings.Count(joined, " -v "), "the container sees the shared folder and its own state, nothing else")
	assert.Contains(t, joined, "--cap-drop ALL")
	assert.Contains(t, joined, "no-new-privileges")
	assert.Contains(t, joined, "crazymax/samba:4.23.15@sha256:")
	assert.NotContains(t, joined, "pa$$w0rd", "the password must not be on the command line")
	assert.Contains(t, run.env, `SHARE_PASSWORD=pa$$w0rd"x\y`)

	script := strings.Join(run.args[len(run.args)-2:], "\n")
	assert.Contains(t, script, "guestok: no")
	assert.Contains(t, script, "password: ${SHARE_PASSWORD}")
	assert.Contains(t, script, "writelist: share")
	assert.NotContains(t, script, "pa$$w0rd")
	info, err := os.Stat(own)
	require.NoError(t, err)
	assert.True(t, info.IsDir(), "the agent makes its own folder")

	st, err := m.Status(context.Background(), "fileserver")
	require.NoError(t, err)
	require.NotEmpty(t, st.Endpoints)
	assert.Equal(t, "smb", st.Endpoints[0].Name)
}

func TestFileServerReadOnlyHasNoWriteList(t *testing.T) {
	shareRootsIn(t)
	run := deployedRun(t, fileServerRequest(map[string]string{"read_only": "yes"}))
	script := strings.Join(run.args[len(run.args)-2:], "\n")
	assert.Contains(t, script, "readonly: yes")
	assert.NotContains(t, script, "writelist")
}

func TestFileServerSharesAChosenFolderAsItIs(t *testing.T) {
	root := shareRootsIn(t)
	folder := filepath.Join(root, "music")
	require.NoError(t, os.MkdirAll(folder, 0o755))
	touch(t, filepath.Join(folder, "a.mp3"), "x")
	run := deployedRun(t, fileServerRequest(map[string]string{"folder": folder, "share": "music", "user": "alice", "owner_uid": "1001"}))
	joined := strings.Join(run.args, " ")
	resolved, err := filepath.EvalSymlinks(folder)
	require.NoError(t, err)
	assert.Contains(t, joined, "-v "+resolved+":/samba/music")
	assert.NotContains(t, joined, "fileserver-files", "no folder of the agent's is shared when one is named")
	script := strings.Join(run.args[len(run.args)-2:], "\n")
	assert.Contains(t, script, "user: alice")
	assert.Contains(t, script, "uid: 1001")
	assert.Contains(t, script, "path: /samba/music")
	_, err = os.Stat(filepath.Join(folder, "a.mp3"))
	assert.NoError(t, err, "the person's files are left as they are")
}

func TestFileServerRefusesFoldersThatAreNotAPlainShareUnderADiskRoot(t *testing.T) {
	root := shareRootsIn(t)
	file := filepath.Join(root, "afile")
	touch(t, file, "x")
	outside := t.TempDir() // a real folder that is not under the root
	linkOut := filepath.Join(root, "link-out")
	require.NoError(t, os.Symlink(outside, linkOut))
	linkEtc := filepath.Join(root, "link-etc")
	require.NoError(t, os.Symlink("/etc", linkEtc))
	cases := map[string]string{
		"the root itself":         root,
		"a system folder":         "/etc",
		"the filesystem root":     "/",
		"the agent's own data":    "/var/lib/pi-agent/apps",
		"a relative path":         "mnt/disk",
		"dot dot":                 root + "/../etc",
		"a link out of the root":  linkOut,
		"a link to /etc":          linkEtc,
		"a file":                  file,
		"missing":                 filepath.Join(root, "nope"),
		"a colon (docker syntax)": root + "/a:/etc",
		"a comma":                 root + "/a,b",
		"a trailing slash":        root + "/",
		"a newline":               root + "/a\nb",
		"double slash":            root + "//x",
	}
	for name, folder := range cases {
		t.Run(name, func(t *testing.T) {
			m := newTestApps(t, &fakeRunner{})
			err := m.Deploy(fileServerRequest(map[string]string{"folder": folder}))
			require.Error(t, err)
			var invalid invalidAppError
			assert.ErrorAs(t, err, &invalid)
		})
	}
}

func TestFileServerRefusesBadSettings(t *testing.T) {
	shareRootsIn(t)
	cases := map[string]map[string]string{
		"no password":        {"password": "x"},
		"root as the user":   {"user": "root"},
		"uppercase user":     {"user": "Alice"},
		"share with a slash": {"share": "a/b"},
		"share name digit":   {"share": "1files"},
		"owner root":         {"owner_uid": "0"},
		"owner too big":      {"owner_uid": "70000"},
		"read only maybe":    {"read_only": "maybe"},
		"bad port":           {"smb_port": "99999"},
		"guest setting":      {"guest": "yes"},
		"unknown image":      {"image": "evil"},
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			m := newTestApps(t, &fakeRunner{})
			req := &pb.DeployAppRequest{App: "fileserver", Settings: s}
			if name != "no password" {
				req.Settings["password"] = "sh4re-pass"
			}
			var invalid invalidAppError
			require.ErrorAs(t, m.Deploy(req), &invalid)
		})
	}
}

func TestFileServerRemovalKeepsTheFiles(t *testing.T) {
	shareRootsIn(t)
	d := &dockerState{hasDocker: true}
	m := newTestApps(t, &fakeRunner{hook: d.hook})
	require.NoError(t, m.Deploy(fileServerRequest(map[string]string{})))
	m.Wait()
	files := filepath.Join(m.dataDir, "fileserver-files")
	touch(t, filepath.Join(files, "holiday.jpg"), "photo")

	// Even when the data is asked to go, only the app's own folder (Samba's state) is deleted.
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "fileserver", DeleteData: true}))
	m.Wait()
	_, err := os.Stat(filepath.Join(m.dataDir, "fileserver"))
	assert.True(t, os.IsNotExist(err))
	b, err := os.ReadFile(filepath.Join(files, "holiday.jpg"))
	require.NoError(t, err)
	assert.Equal(t, "photo", string(b))
}

func TestFileServerConfigNeverHoldsThePassword(t *testing.T) {
	v := map[string]string{"user": "share", "share": "files", "read_only": "no", "owner_uid": "1000"}
	cfg := fileServerConfig(v)
	assert.Contains(t, cfg, "password: ${SHARE_PASSWORD}")
	assert.Contains(t, cfg, "guestok: no")
	assert.Contains(t, cfg, "validusers: share")
	script := fileServerScript(v)
	assert.True(t, strings.HasPrefix(script, "cat > /data/config.yml <<'PICONF'\n"), "a quoted heredoc: nothing in the config is expanded by the shell")
	assert.True(t, strings.HasSuffix(script, "PICONF\nexec /init\n"))
}

// Real Samba, gated: PI_FS_REAL=1 needs Docker and the smbclient program. It deploys the app through the manager with
// the real runner, connects as a client, and checks what the design promises.
func TestRealFileServerOverSMB(t *testing.T) {
	if os.Getenv("PI_FS_REAL") == "" {
		t.Skip("set PI_FS_REAL=1 (needs docker and smbclient) to run this")
	}
	root := shareRootsIn(t)
	m := NewAppManager(newTestApps(t, &fakeRunner{}).logger)
	m.dataDir = filepath.Join(root, "agent")
	m.timeout = 5 * time.Minute
	port := "14446"
	pass := `pa$$w0rd"x\y`
	require.NoError(t, m.Deploy(fileServerRequest(map[string]string{"password": pass, "smb_port": port, "bind_address": "127.0.0.1"})))
	m.Wait()
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "fileserver").Run() })
	st, err := m.Status(context.Background(), "fileserver")
	require.NoError(t, err)
	require.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase, st.Message)

	smb := func(user, pw string, cmd string) (string, error) {
		out, err := exec.Command("smbclient", "//127.0.0.1/files", "-p", port, "-U", user+"%"+pw, "-c", cmd).CombinedOutput()
		return string(out), err
	}
	require.Eventually(t, func() bool { _, err := smb("share", pass, "ls"); return err == nil }, 60*time.Second, time.Second, "Samba never started")

	_, err = smb("share", "wrong-password", "ls")
	assert.Error(t, err, "a wrong password is refused")
	guest, err := exec.Command("smbclient", "//127.0.0.1/files", "-p", port, "-N", "-c", "ls").CombinedOutput()
	assert.Error(t, err, "guests are refused: %s", guest)
	_, err = exec.Command("smbclient", "//127.0.0.1/etc", "-p", port, "-U", "share%"+pass, "-c", "ls").CombinedOutput()
	assert.Error(t, err, "no other folder is a share")

	old, err := exec.Command("smbclient", "//127.0.0.1/files", "-p", port, "-U", "share%"+pass, "--option=client min protocol=NT1", "--option=client max protocol=NT1", "-c", "ls").CombinedOutput()
	assert.Error(t, err, "SMB1 is refused: %s", old)

	up := filepath.Join(t.TempDir(), "hello.txt")
	touch(t, up, "hello")
	_, err = smb("share", pass, "put "+up+" hello.txt")
	require.NoError(t, err)
	shared := filepath.Join(m.dataDir, "fileserver-files", "hello.txt")
	b, err := os.ReadFile(shared)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(b))

	// A lost password: remove the app (keeping its data), deploy again with a new password. Only the new one works.
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "fileserver"}))
	m.Wait()
	renewed := "n3w-Passw0rd-xyz"
	require.NoError(t, m.Deploy(fileServerRequest(map[string]string{"password": renewed, "smb_port": port, "bind_address": "127.0.0.1", SettingExistingData: "reuse"})))
	m.Wait()
	require.Eventually(t, func() bool { _, err := smb("share", renewed, "ls"); return err == nil }, 60*time.Second, time.Second, "the new password is never accepted")
	_, err = smb("share", pass, "ls")
	assert.Error(t, err, "the old password no longer works")
	again, err := os.ReadFile(shared)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(again), "the files are still there")

	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "fileserver", DeleteData: true}))
	m.Wait()
	_, err = os.Stat(shared)
	assert.NoError(t, err, "the files stay when the app is removed, even with its data deleted")
	out, _ := exec.Command("docker", "ps", "-a", "--filter", "name=fileserver", "--format", "{{.Names}}").Output()
	assert.Empty(t, strings.TrimSpace(string(out)), "the container is gone")
}

// Docker 29 says "error: no such object" in lower case when a container is not there. That is "not deployed", not a
// failure to ask, or no app could ever be deployed on a node with that Docker.
func TestANewDockersLowerCaseNoSuchObjectMeansNotDeployed(t *testing.T) {
	shareRootsIn(t)
	for _, msg := range []string{"Error: No such object: fileserver", "error: no such object: fileserver"} {
		d := &dockerState{hasDocker: true}
		runner := &fakeRunner{hook: func(c runCall) ([]byte, error) {
			if c.name == "docker" && c.args[0] == "inspect" && !d.exists {
				return []byte(msg), errors.New("exit status 1")
			}
			return d.hook(c)
		}}
		m := newTestApps(t, runner)
		require.NoError(t, m.Deploy(fileServerRequest(map[string]string{})), msg)
		m.Wait()
		st, err := m.Status(context.Background(), "fileserver")
		require.NoError(t, err)
		assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase, msg)
	}
}

func TestTheConfigSwitchesSMB1OffByName(t *testing.T) {
	cfg := fileServerConfig(map[string]string{"user": "share", "share": "files", "owner_uid": "1000", "read_only": "no"})
	assert.Contains(t, cfg, `"server min protocol = SMB2_02"`)
}

// The deploy can wait minutes for Docker between the first check and the start: the folder is looked at again.
func TestTheFolderIsCheckedAgainJustBeforeTheContainerStarts(t *testing.T) {
	root := shareRootsIn(t)
	appDir := filepath.Join(root, "agent", "fileserver")
	require.NoError(t, os.MkdirAll(appDir, 0o750))
	other := filepath.Join(root, "other")
	require.NoError(t, os.MkdirAll(other, 0o750))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(other, link))

	// A link that led somewhere else when it was checked now leads to another place.
	accepted, err := resolveShareFolder(link)
	require.NoError(t, err)
	v := map[string]string{"folder": accepted, "owner_uid": "1000"}
	require.NoError(t, prepareFileServer(v, appDir))
	elsewhere := filepath.Join(root, "elsewhere")
	require.NoError(t, os.MkdirAll(elsewhere, 0o750))
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(elsewhere, link))
	assert.Error(t, recheckShareFolder(link, appDir), "a path that now resolves elsewhere is not the one accepted")
	require.NoError(t, os.RemoveAll(other))
	assert.Error(t, prepareFileServer(v, appDir), "a folder that has gone is refused")
}

func TestAFolderThatHoldsTheAgentsOwnDataIsRefused(t *testing.T) {
	root := shareRootsIn(t)
	appDir := filepath.Join(root, "agent", "apps", "fileserver")
	require.NoError(t, os.MkdirAll(appDir, 0o750))
	assert.Error(t, recheckShareFolder(root, appDir), "a place disks are mounted is not itself a folder to share")
	for _, folder := range []string{filepath.Join(root, "agent"), filepath.Join(root, "agent", "apps")} {
		err := recheckShareFolder(folder, appDir)
		require.Error(t, err, folder)
		assert.Contains(t, err.Error(), "agent's own data")
	}
	// The agent's data folder, wherever it is, counts too; a sibling folder is fine.
	data := filepath.Join(root, "pi-agent")
	require.NoError(t, os.MkdirAll(filepath.Join(data, "keys"), 0o750))
	old := agentDataDirs
	agentDataDirs = []string{data}
	t.Cleanup(func() { agentDataDirs = old })
	assert.Error(t, recheckShareFolder(data, appDir))
	assert.Error(t, recheckShareFolder(filepath.Join(data, "keys"), appDir))
	media := filepath.Join(root, "media")
	require.NoError(t, os.MkdirAll(media, 0o750))
	assert.NoError(t, recheckShareFolder(media, appDir))
}
