package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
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

// Real Gitea, gated: PI_GITEA_REAL=1 needs Docker and git. It deploys the app through the manager with the real
// runner and checks what the design promises, then removes it and deploys it again over the kept repositories.
func TestRealGiteaServer(t *testing.T) {
	if os.Getenv("PI_GITEA_REAL") == "" {
		t.Skip("set PI_GITEA_REAL=1 (needs docker and git) to run this")
	}
	m := NewAppManager(newTestApps(t, &fakeRunner{}).logger)
	m.dataDir = filepath.Join(t.TempDir(), "apps")
	m.timeout = 6 * time.Minute
	m.setupPoll = 2 * time.Second
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "gitea").Run() })
	web, ssh := "13030", "12222"
	pass := `Tr0ub4dor-"and"\more$HOME`
	deploy := func(password string, extra map[string]string) {
		settings := map[string]string{"web_port": web, "ssh_port": ssh, "bind_address": "127.0.0.1", "admin_password": password}
		for k, v := range extra {
			settings[k] = v
		}
		require.NoError(t, m.Deploy(&pb.DeployAppRequest{App: "gitea", Settings: settings}))
		m.Wait()
		st, err := m.Status(context.Background(), "gitea")
		require.NoError(t, err)
		require.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase, st.Message)
		require.NotContains(t, st.Message, "not finished", st.Message)
	}
	base := "http://127.0.0.1:" + web
	call := func(method, path, user, password, body string) (int, string, http.Header) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		if user != "" {
			req.SetBasicAuth(user, password)
		}
		req.Header.Set("Content-Type", "application/json")
		c := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}

	deploy(pass, nil)
	// What must hold on every start, including a redeploy over kept data.
	locked := func(when string) {
		code, _, _ := call("GET", "/api/healthz", "", "", "")
		assert.Equal(t, 200, code, when)
		code, _, hdr := call("GET", "/explore/repos", "", "", "")
		assert.Contains(t, []int{302, 303}, code, when+": an anonymous visitor is sent to sign in")
		assert.Contains(t, hdr.Get("Location"), "login", when)
		call("POST", "/user/sign_up", "", "", "user_name=intruder&email=i%40example.com&password=Intrud3r-pass-12&retype=Intrud3r-pass-12")
		code, _, _ = call("GET", "/api/v1/user", "intruder", "Intrud3r-pass-12", "")
		assert.Equal(t, 401, code, when+": open registration is off: nobody can make an account")
		code, _, _ = call("GET", "/install", "", "", "")
		assert.NotEqual(t, 200, code, when+": the install page is locked")
	}
	locked("after the first start")
	code, _, _ := call("GET", "/api/v1/user", "owner", "wrong-password-xyz", "")
	assert.Equal(t, 401, code)
	code, body, _ := call("GET", "/api/v1/user", "owner", pass, "")
	require.Equal(t, 200, code, body)
	assert.Contains(t, body, `"is_admin":true`)

	// A repository, to see the addresses it advertises and to keep across the removal.
	code, body, _ = call("POST", "/api/v1/user/repos", "owner", pass, `{"name":"keepme","auto_init":true,"private":true}`)
	require.Equal(t, 201, code, body)
	var repo struct {
		CloneURL string `json:"clone_url"`
		SSHURL   string `json:"ssh_url"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &repo))
	assert.Equal(t, base+"/owner/keepme.git", repo.CloneURL, "the site address is right from the start")
	assert.Contains(t, repo.SSHURL, ":"+ssh+"/owner/keepme.git", "git over SSH names its own port")
	code, body, _ = call("GET", "/api/v1/repos/owner/keepme", "owner", pass, "")
	assert.Contains(t, body, `"has_actions":false`, "Actions is off")
	clone := func(user, password string) error {
		dir := t.TempDir()
		u := strings.Replace(repo.CloneURL, "http://", "http://"+user+":"+password+"@", 1)
		return exec.Command("git", "clone", "-q", u, filepath.Join(dir, "r")).Run()
	}
	require.NoError(t, clone("owner", pass))
	assert.Error(t, clone("owner", "wrong-password-xyz"))

	st, err := m.Status(context.Background(), "gitea")
	require.NoError(t, err)
	var seen []string
	for _, e := range st.Endpoints {
		seen = append(seen, e.Name)
	}
	assert.ElementsMatch(t, []string{"web", "ssh"}, seen)

	// Remove, keeping the data: the repositories stay. Deploy again over them with a new password.
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "gitea"}))
	m.Wait()
	deploy(`N3w-pass\"word`, map[string]string{SettingExistingData: "reuse"})
	code, _, _ = call("GET", "/api/v1/user", "owner", pass, "")
	assert.Equal(t, 401, code, "the old password no longer works")
	code, body, _ = call("GET", "/api/v1/repos/owner/keepme", "owner", `N3w-pass\"word`, "")
	assert.Equal(t, 200, code, "the repository is still there")
	assert.Contains(t, body, `"has_actions":false`, "Actions is still off after the redeploy")
	locked("after the redeploy")

	// Turning CI on for a Git server that already has repositories: remove it keeping the data, start it with actions
	// on over the kept data. The repositories stay, and the sign-in locks still hold.
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "gitea"}))
	m.Wait()
	deploy(`Th1rd-pass\"word`, map[string]string{SettingExistingData: "reuse", "actions": "true"})
	code, body, _ = call("GET", "/api/v1/repos/owner/keepme", "owner", `Th1rd-pass\"word`, "")
	assert.Equal(t, 200, code, "the repository is still there with CI on")
	// A repository made while CI was off does not have it among its units: turning CI on for the server does not turn it on
	// for the repository, which is done in the repository's own settings (here, through the API).
	assert.Contains(t, body, `"has_actions":false`, "a repository made earlier still has CI off")
	code, body, _ = call("PATCH", "/api/v1/repos/owner/keepme", "owner", `Th1rd-pass\"word`, `{"has_actions":true}`)
	require.Equal(t, 200, code, body)
	assert.Contains(t, body, `"has_actions":true`, "it can be turned on for that repository now that the server allows it")
	code, body, _ = call("POST", "/api/v1/user/repos", "owner", `Th1rd-pass\"word`, `{"name":"after","auto_init":true,"private":true}`)
	require.Equal(t, 201, code, body)
	assert.Contains(t, body, `"has_actions":true`, "a repository made now has CI from the start")
	locked("after turning CI on")

	// Only a removal that asks for it deletes them.
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "gitea", DeleteData: true}))
	m.Wait()
	_, err = os.Stat(filepath.Join(m.dataDir, "gitea"))
	assert.True(t, os.IsNotExist(err))
}
