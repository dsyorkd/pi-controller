package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func giteaRequest(settings map[string]string) *pb.DeployAppRequest {
	if settings["admin_password"] == "" {
		settings["admin_password"] = "Passw0rd-for-owner"
	}
	return &pb.DeployAppRequest{App: "gitea", Settings: settings}
}

// giteaDocker is docker as Gitea's deploy sees it: running containers answer the health check, and `gitea admin`
// commands are recorded with the environment they were given.
type giteaDocker struct {
	dockerState
	mu       sync.Mutex
	execs    []runCall
	existing bool // the administrator is already there
	health   int  // health checks that fail before one passes
}

func (g *giteaDocker) hook(c runCall) ([]byte, error) {
	if c.name == "docker" && len(c.args) > 0 && c.args[0] == "exec" {
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(c.args) > 2 && c.args[1] == "gitea" && c.args[2] == "wget" {
			if g.health > 0 {
				g.health--
				return nil, errors.New("not yet")
			}
			return []byte(`{"status":"pass"}`), nil
		}
		g.execs = append(g.execs, c)
		script := c.args[len(c.args)-4]
		if strings.Contains(script, "user create") && g.existing {
			return []byte("Command error: user already exists"), errors.New("exit 1")
		}
		return nil, nil
	}
	return g.dockerState.hook(c)
}

func newGiteaApps(t *testing.T, g *giteaDocker) *AppManager {
	t.Helper()
	g.hasDocker = true
	m := newTestApps(t, &fakeRunner{hook: g.hook})
	m.setupPoll = 0
	return m
}

func TestGiteaDeployArgsAndSettings(t *testing.T) {
	g := &giteaDocker{}
	m := newGiteaApps(t, g)
	require.NoError(t, m.Deploy(giteaRequest(map[string]string{})))
	m.Wait()
	runner := m.runner.(*fakeRunner)
	var run runCall
	for _, c := range runner.calls {
		if c.name == "docker" && c.args[0] == "run" {
			run = c
		}
	}
	require.NotEmpty(t, run.args)
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "192.168.4.20:3030:3000/tcp", "the web page listens on the node's own address")
	assert.Contains(t, joined, "192.168.4.20:2222:2222/tcp", "git over SSH has its own port")
	assert.Contains(t, joined, "GITEA__server__ROOT_URL=http://192.168.4.20:3030/", "the site address is set from the start")
	assert.Contains(t, joined, "GITEA__server__SSH_PORT=2222")
	assert.Contains(t, joined, "GITEA__security__INSTALL_LOCK=true")
	assert.Contains(t, joined, "GITEA__service__DISABLE_REGISTRATION=true")
	assert.Contains(t, joined, "GITEA__service__REQUIRE_SIGNIN_VIEW=true")
	assert.Contains(t, joined, "GITEA__actions__ENABLED=false")
	assert.Contains(t, joined, "--cap-drop ALL")
	assert.Contains(t, joined, "no-new-privileges")
	assert.NotContains(t, joined, "Passw0rd-for-owner", "the password is not in the container's arguments")
	for _, c := range runner.calls {
		assert.NotContains(t, strings.Join(c.args, " "), "Passw0rd-for-owner", "no command line carries the password: %v", c.args)
	}
}

func TestGiteaAdministratorIsMadeWithThePasswordInTheEnvironmentOnly(t *testing.T) {
	g := &giteaDocker{health: 2}
	m := newGiteaApps(t, g)
	require.NoError(t, m.Deploy(giteaRequest(map[string]string{"admin_user": "spencer", "admin_email": "s@example.com"})))
	m.Wait()
	require.Len(t, g.execs, 1)
	c := g.execs[0]
	assert.Contains(t, c.env, "GITEA_ADMIN_PASSWORD=Passw0rd-for-owner")
	assert.Equal(t, []string{"spencer", "s@example.com"}, c.args[len(c.args)-2:])
	assert.NotContains(t, strings.Join(c.args, " "), "Passw0rd", "the real password is passed by name only")
	st, err := m.Status(context.Background(), "gitea")
	require.NoError(t, err)
	assert.NotContains(t, st.Message, "not finished")
}

// Gitea's own command takes a password only as an argument, which any local user can read from /proc. The script
// gives it a one-time random one and sets the real password through the API from files only the container user reads.
func TestGiteaAdminScriptKeepsTheRealPasswordOutOfArguments(t *testing.T) {
	assert.NotContains(t, giteaAdminScript, "--password \"$GITEA_ADMIN_PASSWORD\"", "the real password is never an argument")
	assert.Contains(t, giteaAdminScript, "--password \"$tmp\"", "the account is made with a one-time password")
	assert.Contains(t, giteaAdminScript, "change-password", "an existing account of that name is taken over the same way")
	assert.Contains(t, giteaAdminScript, "/api/v1/admin/users/", "the real password is set through the API")
	assert.Contains(t, giteaAdminScript, "umask 077")
	assert.Contains(t, giteaAdminScript, "rm -rf", "the temporary files are removed")
	for _, line := range strings.Split(giteaAdminScript, "\n") {
		if strings.Contains(line, "curl ") {
			assert.NotContains(t, line, "GITEA_ADMIN_PASSWORD", "curl is given a file, not the password")
		}
	}
}

func TestGiteaAFailedAdministratorIsSaidPlainly(t *testing.T) {
	g := &giteaDocker{}
	m := newGiteaApps(t, g)
	runner := m.runner.(*fakeRunner)
	inner := runner.hook
	runner.hook = func(c runCall) ([]byte, error) {
		if c.name == "docker" && len(c.args) > 0 && c.args[0] == "exec" && len(c.args) > 2 && c.args[2] != "wget" {
			return []byte("boom"), errors.New("exit 1")
		}
		return inner(c)
	}
	require.NoError(t, m.Deploy(giteaRequest(map[string]string{})))
	m.Wait()
	st, err := m.Status(context.Background(), "gitea")
	require.NoError(t, err)
	assert.Contains(t, st.Message, "could not make the administrator")
	assert.Contains(t, st.Message, "Finish it yourself")
}

func TestGiteaRefusesBadSettings(t *testing.T) {
	m := newGiteaApps(t, &giteaDocker{})
	cases := map[string]map[string]string{
		"reserved name":           {"admin_user": "admin"},
		"upper case name":         {"admin_user": "Owner"},
		"SSH on the node's port":  {"ssh_port": "22"},
		"bad port":                {"web_port": "0"},
		"address with a path":     {"site_url": "http://git.lan/path"},
		"address with an account": {"site_url": "http://u:p@git.lan/"},
		"not http":                {"site_url": "ftp://git.lan/"},
		"bad email":               {"admin_email": "nope"},
		"short password":          {"admin_password": "short"},
	}
	for name, s := range cases {
		assert.Error(t, m.Deploy(giteaRequest(s)), name)
	}
	assert.Error(t, m.Deploy(&pb.DeployAppRequest{App: "gitea", Settings: map[string]string{}}), "a password is needed")
}

func TestGiteaSiteAddress(t *testing.T) {
	assert.Equal(t, "https://git.lan/", giteaSiteURL(map[string]string{"site_url": "https://git.lan", "web_port": "3030"}))
	assert.Equal(t, "http://[fd00::5]:3030/", giteaSiteURL(map[string]string{"bind_address": "fd00::5", "web_port": "3030"}))
	assert.Equal(t, "http://10.0.0.5:3030/", giteaSiteURL(map[string]string{"bind_address": "10.0.0.5", "web_port": "3030"}))
}

func TestGiteaRefusesTheSamePortForWebAndSSH(t *testing.T) {
	m := newGiteaApps(t, &giteaDocker{health: 1})
	err := m.Deploy(giteaRequest(map[string]string{"web_port": "3030", "ssh_port": "3030"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must differ")
}

func TestGiteaActionsAreOffUnlessAskedFor(t *testing.T) {
	for want, settings := range map[string]map[string]string{"false": {}, "true": {"actions": "true"}} {
		m := newGiteaApps(t, &giteaDocker{})
		require.NoError(t, m.Deploy(giteaRequest(settings)))
		m.Wait()
		var run runCall
		for _, c := range m.runner.(*fakeRunner).calls {
			if c.name == "docker" && c.args[0] == "run" {
				run = c
			}
		}
		assert.Contains(t, strings.Join(run.args, " "), "GITEA__actions__ENABLED="+want)
	}
	m := newGiteaApps(t, &giteaDocker{})
	err := m.Deploy(giteaRequest(map[string]string{"actions": "yes"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be true or false")
}
