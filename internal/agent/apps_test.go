package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

func newTestApps(t *testing.T, runner *fakeRunner) *AppManager {
	t.Helper()
	m := NewAppManager(logger.Default())
	m.runner = runner
	m.units = installUnits{} // tests do not start units
	m.dataDir = t.TempDir()
	m.k3sBinary = "" // tests choose whether K3s is installed
	old := primaryAddress
	primaryAddress = func() string { return "192.168.4.20" }
	t.Cleanup(func() { primaryAddress = old })
	m.fetch = func(context.Context, string) ([]byte, error) { return []byte("#!/bin/sh\n"), nil }
	return m
}

// dockerState fakes docker: a container exists once `docker run` has been called.
type dockerState struct {
	hasDocker bool
	exists    bool
	status    string
	runErr    error
	bind      string // what the container's bind label says
}

func (d *dockerState) hook(c runCall) ([]byte, error) {
	switch {
	case c.name == "docker" && c.args[0] == "--version":
		if d.hasDocker {
			return []byte("Docker version 27"), nil
		}
		return nil, errors.New("not found")
	case c.name == "sh":
		d.hasDocker = true
	case c.name == "docker" && c.args[0] == "inspect":
		if !d.exists {
			return []byte("Error: No such object"), errors.New("exit 1")
		}
		return []byte(d.status + " 8081 " + d.bind + "\n"), nil
	case c.name == "docker" && c.args[0] == "run":
		if d.runErr != nil {
			return []byte("port is already allocated"), d.runErr
		}
		d.exists, d.status = true, "running"
	case c.name == "docker" && c.args[0] == "rm":
		d.exists = false
	}
	return nil, nil
}

func piholeRequest(settings map[string]string) *pb.DeployAppRequest {
	return &pb.DeployAppRequest{App: "pihole", Settings: settings}
}

func TestAppDeployValidation(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	cases := map[string]*pb.DeployAppRequest{
		"unknown app":      {App: "nope"},
		"no password":      piholeRequest(nil),
		"short password":   piholeRequest(map[string]string{"password": "short"}),
		"space in pass":    piholeRequest(map[string]string{"password": "has a space1"}),
		"bad timezone":     piholeRequest(map[string]string{"password": "longenough", "timezone": "A B; rm"}),
		"bad web port":     piholeRequest(map[string]string{"password": "longenough", "web_port": "70000"}),
		"dns port as web":  piholeRequest(map[string]string{"password": "longenough", "web_port": "53"}),
		"unknown setting":  piholeRequest(map[string]string{"password": "longenough", "image": "evil:latest"}),
		"non numeric port": piholeRequest(map[string]string{"password": "longenough", "web_port": "abc"}),
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			err := m.Deploy(req)
			require.Error(t, err)
			var invalid invalidAppError
			assert.ErrorAs(t, err, &invalid)
		})
	}
}

func TestAppDeployPihole(t *testing.T) {
	d := &dockerState{hasDocker: true}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)

	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass", "timezone": "Europe/London", "web_port": "8088"})))
	m.Wait()

	var run runCall
	for _, c := range runner.calls {
		if c.name == "docker" && c.args[0] == "run" {
			run = c
		}
	}
	require.NotEmpty(t, run.args, "docker run was not called")
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "--name pihole")
	assert.Contains(t, joined, "--restart unless-stopped")
	assert.Contains(t, joined, "8088:80/tcp")
	assert.Contains(t, joined, "TZ=Europe/London")
	assert.Contains(t, joined, "pihole/pihole:latest")
	assert.NotContains(t, joined, "s3cr3tpass", "the password must not be on the command line")
	assert.Contains(t, run.env, "FTLCONF_webserver_api_password=s3cr3tpass")

	st, err := m.Status(context.Background(), "pihole")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
	assert.True(t, strings.HasPrefix(st.Image, "pihole/pihole:latest@sha256:"), st.Image)
	require.NotEmpty(t, st.Endpoints)
	assert.Equal(t, "web", st.Endpoints[0].Name)

	// A second deploy is refused until the first is removed.
	err = m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already deployed")
}

func TestAppDeployInstallsDockerFirst(t *testing.T) {
	d := &dockerState{}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)

	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	m.Wait()

	var names []string
	for _, c := range runner.calls {
		names = append(names, c.name+" "+c.args[0])
	}
	shIdx, runIdx := -1, -1
	for i, n := range names {
		if strings.HasPrefix(n, "sh ") && shIdx < 0 {
			shIdx = i
		}
		if n == "docker run" {
			runIdx = i
		}
	}
	require.GreaterOrEqual(t, shIdx, 0, "Docker install script should run: %v", names)
	assert.Less(t, shIdx, runIdx)
	st, _ := m.Status(context.Background(), "pihole")
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
}

func TestAppDeployFailureIsReportedAndRetryable(t *testing.T) {
	d := &dockerState{hasDocker: true, runErr: errors.New("exit 125")}
	m := newTestApps(t, &fakeRunner{hook: d.hook})

	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	m.Wait()
	st, err := m.Status(context.Background(), "pihole")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_FAILED, st.Phase)
	assert.Contains(t, st.Message, "port is already allocated")

	d.runErr = nil
	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	m.Wait()
	st, _ = m.Status(context.Background(), "pihole")
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
	assert.Empty(t, st.Message)
}

func TestAppStatusStoppedAndNotDeployed(t *testing.T) {
	d := &dockerState{hasDocker: true}
	m := newTestApps(t, &fakeRunner{hook: d.hook})

	st, err := m.Status(context.Background(), "pihole")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_NOT_DEPLOYED, st.Phase)

	d.exists, d.status = true, "exited"
	st, _ = m.Status(context.Background(), "pihole")
	assert.Equal(t, pb.AppPhase_APP_PHASE_STOPPED, st.Phase)

	_, err = m.Status(context.Background(), "nope")
	assert.Error(t, err)
}

func TestAppRemove(t *testing.T) {
	d := &dockerState{hasDocker: true, exists: true, status: "running"}
	m := newTestApps(t, &fakeRunner{hook: d.hook})

	dataDir := filepath.Join(m.dataDir, "pihole")
	require.NoError(t, os.MkdirAll(dataDir, 0o750))
	touch(t, filepath.Join(dataDir, "gravity.db"), "x")

	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "pihole"}))
	m.Wait()
	st, _ := m.Status(context.Background(), "pihole")
	assert.Equal(t, pb.AppPhase_APP_PHASE_NOT_DEPLOYED, st.Phase)
	_, err := os.Stat(filepath.Join(dataDir, "gravity.db"))
	assert.NoError(t, err, "data is kept unless asked to delete it")

	err = m.Remove(&pb.RemoveAppRequest{App: "pihole"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not deployed")

	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "pihole", DeleteData: true}))
	m.Wait()
	_, err = os.Stat(dataDir)
	assert.True(t, os.IsNotExist(err))
}

func TestAppBusyRefusesSecondOperation(t *testing.T) {
	d := &dockerState{hasDocker: true}
	block := make(chan struct{})
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	// Block only the docker run step so the deploy stays in progress.
	runner.hook = func(c runCall) ([]byte, error) {
		if c.name == "docker" && c.args[0] == "run" {
			<-block
		}
		return d.hook(c)
	}

	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	st, _ := m.Status(context.Background(), "pihole")
	assert.Equal(t, pb.AppPhase_APP_PHASE_DEPLOYING, st.Phase)
	err := m.Remove(&pb.RemoveAppRequest{App: "pihole"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in progress")
	close(block)
	m.Wait()
}

func deployedRun(t *testing.T, req *pb.DeployAppRequest) runCall {
	t.Helper()
	d := &dockerState{hasDocker: true}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	require.NoError(t, m.Deploy(req))
	m.Wait()
	for _, c := range runner.calls {
		if c.name == "docker" && c.args[0] == "run" {
			return c
		}
	}
	t.Fatal("docker run was not called")
	return runCall{}
}

func TestDeployMariaDB(t *testing.T) {
	run := deployedRun(t, &pb.DeployAppRequest{App: "mariadb", Settings: map[string]string{"password": "s3cr3tpass", "database": "shop"}})
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "mariadb:11")
	assert.Contains(t, joined, "3306:3306/tcp")
	assert.Contains(t, joined, "MARIADB_DATABASE=shop")
	assert.Contains(t, joined, "MARIADB_USER=app")
	assert.Contains(t, joined, "MARIADB_RANDOM_ROOT_PASSWORD=1")
	assert.NotContains(t, joined, "s3cr3tpass")
	assert.Contains(t, run.env, "MARIADB_PASSWORD=s3cr3tpass")
}

func TestDeployWordPressPointsAtTheDatabase(t *testing.T) {
	run := deployedRun(t, &pb.DeployAppRequest{App: "wordpress", Settings: map[string]string{
		"db_host": "192.168.1.50", "db_password": "s3cr3tpass", "db_name": "shop", "web_port": "8080"}})
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "WORDPRESS_DB_HOST=192.168.1.50:3306")
	assert.Contains(t, joined, "WORDPRESS_DB_NAME=shop")
	assert.Contains(t, joined, "8080:80/tcp")
	assert.NotContains(t, joined, "s3cr3tpass")
	assert.Contains(t, run.env, "WORDPRESS_DB_PASSWORD=s3cr3tpass")
}

func TestDeployLoadBalancerSpreadsOverTheBackends(t *testing.T) {
	run := deployedRun(t, &pb.DeployAppRequest{App: "loadbalancer", Settings: map[string]string{
		"backends": "192.168.4.20:8082,web-2.lan:8082", "web_port": "8085"}})
	joined := strings.Join(run.args, " ")
	assert.Contains(t, joined, "8085:80/tcp")
	assert.Contains(t, joined, "server 192.168.4.20:8082 max_fails=2")
	assert.Contains(t, joined, "server web-2.lan:8082 max_fails=2")
	assert.Contains(t, joined, "proxy_pass http://app;")
	assert.Contains(t, joined, "proxy_connect_timeout 2s") // a dead server is skipped quickly
	// $http_host keeps the port: with $host, WordPress redirected visitors to port 80.
	assert.Contains(t, joined, "proxy_set_header Host $http_host;")
	assert.NotContains(t, joined, "Host $host;")
	// The image comes before the command that writes the config and starts nginx.
	image := indexOf(run.args, "nginx:alpine@sha256:") // the readable tag stays beside the digest
	require.GreaterOrEqual(t, image, 0)
	assert.Equal(t, "-c", run.args[image+1])
	assert.Contains(t, run.args[image+2], "exec nginx")
	assert.Empty(t, run.env)
}

// indexOf finds the first element that starts with want.
func indexOf(list []string, want string) int {
	for i, v := range list {
		if strings.HasPrefix(v, want) {
			return i
		}
	}
	return -1
}

func TestLoadBalancerRejectsBadBackends(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	for name, backends := range map[string]string{
		"missing":        "",
		"no port":        "192.168.4.20",
		"bad port":       "192.168.4.20:99999",
		"injection":      "10.0.0.1:80; } server { listen 22",
		"newline":        "10.0.0.1:80\nserver evil:1",
		"too many":       strings.Repeat("10.0.0.1:80,", 8) + "10.0.0.2:80",
		"trailing comma": "10.0.0.1:80,",
	} {
		t.Run(name, func(t *testing.T) {
			err := m.Deploy(&pb.DeployAppRequest{App: "loadbalancer", Settings: map[string]string{"backends": backends}})
			var invalid invalidAppError
			require.ErrorAs(t, err, &invalid)
		})
	}
}

func TestDeployMariaDBPrimaryAndReplica(t *testing.T) {
	primary := deployedRun(t, &pb.DeployAppRequest{App: "mariadb", Settings: map[string]string{
		"password": "s3cr3tpass", "replication": "primary", "repl_password": "replpass12"}})
	joined := strings.Join(primary.args, " ")
	assert.Contains(t, joined, "--entrypoint sh")
	assert.Contains(t, joined, "MARIADB_DATABASE=app")
	assert.Contains(t, joined, "--server-id=1 --log-bin=mysql-bin")
	assert.Contains(t, joined, "CREATE USER 'repl'@'%' IDENTIFIED BY '${REPL_PASSWORD}'")
	assert.NotContains(t, joined, "replpass12", "the replication password travels in the environment")
	assert.Contains(t, primary.env, "REPL_PASSWORD=replpass12")

	replica := deployedRun(t, &pb.DeployAppRequest{App: "mariadb", Settings: map[string]string{
		"password": "s3cr3tpass", "replication": "replica", "repl_password": "replpass12", "primary_host": "192.168.4.20", "primary_port": "3307"}})
	joined = strings.Join(replica.args, " ")
	assert.Contains(t, joined, "--server-id=2")
	assert.Contains(t, joined, "--read-only=1")
	assert.Contains(t, joined, "MASTER_HOST='192.168.4.20', MASTER_PORT=3307")
	assert.NotContains(t, joined, "MARIADB_DATABASE", "a replica copies the database from the primary")
}

func TestMariaDBReplicationNeedsItsSettings(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	for name, s := range map[string]map[string]string{
		"no repl password":   {"password": "s3cr3tpass", "replication": "primary"},
		"replica no primary": {"password": "s3cr3tpass", "replication": "replica", "repl_password": "replpass12"},
		"bad mode":           {"password": "s3cr3tpass", "replication": "both"},
		"quote in repl pw":   {"password": "s3cr3tpass", "replication": "primary", "repl_password": "abc'def12345"},
		"backslash repl pw":  {"password": "s3cr3tpass", "replication": "primary", "repl_password": `abc\def12345`},
		"semicolon repl pw":  {"password": "s3cr3tpass", "replication": "primary", "repl_password": "abcdef12;drop"},
		"injection in host":  {"password": "s3cr3tpass", "replication": "replica", "repl_password": "replpass12", "primary_host": "x'; DROP"},
	} {
		t.Run(name, func(t *testing.T) {
			var invalid invalidAppError
			require.ErrorAs(t, m.Deploy(&pb.DeployAppRequest{App: "mariadb", Settings: s}), &invalid)
		})
	}
}

func TestDeployMonitoringApps(t *testing.T) {
	exporter := deployedRun(t, &pb.DeployAppRequest{App: "nodeexporter"})
	joined := strings.Join(exporter.args, " ")
	assert.Contains(t, joined, "--network host")
	assert.Contains(t, joined, "--web.listen-address=192.168.4.20:19100")

	prom := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": "192.168.4.20:19100,pi-04.lan:19100"}})
	joined = strings.Join(prom.args, " ")
	assert.Contains(t, joined, `- "192.168.4.20:19100"`)
	assert.Contains(t, joined, `- "pi-04.lan:19100"`)
	assert.Contains(t, joined, "9090:9090/tcp")

	graf := deployedRun(t, &pb.DeployAppRequest{App: "grafana", Settings: map[string]string{
		"prometheus_url": "http://192.168.4.20:9090", "password": "grafpass12", "dashboard": `{"uid":"pi-nodes"}`}})
	joined = strings.Join(graf.args, " ")
	assert.Contains(t, joined, "url: http://192.168.4.20:9090")
	assert.Contains(t, joined, `GF_DASHBOARD={"uid":"pi-nodes"}`)
	assert.NotContains(t, joined, "grafpass12")
	assert.Contains(t, graf.env, "GF_SECURITY_ADMIN_PASSWORD=grafpass12")
}

func TestMonitoringAppsRejectBadSettings(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	for name, req := range map[string]*pb.DeployAppRequest{
		"prometheus no targets":  {App: "prometheus"},
		"prometheus injection":   {App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1:80\"]\nevil: 1"}},
		"prometheus no port":     {App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1"}},
		"grafana no url":         {App: "grafana", Settings: map[string]string{"password": "grafpass12"}},
		"grafana url with path":  {App: "grafana", Settings: map[string]string{"prometheus_url": "http://x:9090/\nevil", "password": "grafpass12"}},
		"grafana dashboard junk": {App: "grafana", Settings: map[string]string{"prometheus_url": "http://x:9090", "password": "grafpass12", "dashboard": "{not json"}},
		"grafana no password":    {App: "grafana", Settings: map[string]string{"prometheus_url": "http://x:9090"}},
	} {
		t.Run(name, func(t *testing.T) {
			var invalid invalidAppError
			require.ErrorAs(t, m.Deploy(req), &invalid)
		})
	}
}

func TestCatalogAppsRejectBadSettings(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	good := "longenough"
	cases := map[string]*pb.DeployAppRequest{
		"mariadb no password":     {App: "mariadb"},
		"mariadb bad database":    {App: "mariadb", Settings: map[string]string{"password": good, "database": "Robert'); DROP"}},
		"mariadb bad port":        {App: "mariadb", Settings: map[string]string{"password": good, "db_port": "0"}},
		"mariadb unknown setting": {App: "mariadb", Settings: map[string]string{"password": good, "image": "x"}},
		"wordpress no db host":    {App: "wordpress", Settings: map[string]string{"db_password": good}},
		"wordpress bad db host":   {App: "wordpress", Settings: map[string]string{"db_host": "host; rm -rf /", "db_password": good}},
		"wordpress no password":   {App: "wordpress", Settings: map[string]string{"db_host": "10.0.0.5"}},
		"wordpress dns web port":  {App: "wordpress", Settings: map[string]string{"db_host": "10.0.0.5", "db_password": good, "web_port": "53"}},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			err := m.Deploy(req)
			require.Error(t, err)
			var invalid invalidAppError
			assert.ErrorAs(t, err, &invalid)
		})
	}
}

func TestStatusReportsEachAppsEndpoints(t *testing.T) {
	d := &dockerState{hasDocker: true, exists: true, status: "running"}
	m := newTestApps(t, &fakeRunner{hook: d.hook})
	st, err := m.Status(context.Background(), "mariadb")
	require.NoError(t, err)
	require.Len(t, st.Endpoints, 1)
	assert.Equal(t, "database", st.Endpoints[0].Name)
	assert.EqualValues(t, 8081, st.Endpoints[0].Port, "the fake reports port 8081 on its label")
}

func TestAppDeployRefusesK3sPort(t *testing.T) {
	d := &dockerState{hasDocker: true}
	m := newTestApps(t, &fakeRunner{hook: d.hook})
	bin := filepath.Join(t.TempDir(), "k3s")
	require.NoError(t, os.WriteFile(bin, nil, 0o755))
	m.k3sBinary = bin

	err := m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass", "web_port": "80"}))
	require.Error(t, err)
	var invalid invalidAppError
	require.ErrorAs(t, err, &invalid)
	assert.Contains(t, err.Error(), "K3s ingress")
	assert.Contains(t, err.Error(), "try 8080")

	// Without K3s on the node, port 80 is fine.
	m.k3sBinary = ""
	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass", "web_port": "80"})))
	m.Wait()
}

func TestAppDeployRefusesListeningPortAndSuggestsFreeOne(t *testing.T) {
	d := &dockerState{hasDocker: true}
	hook := func(c runCall) ([]byte, error) {
		if c.name == "ss" {
			return []byte("LISTEN 0 4096 0.0.0.0:8081 0.0.0.0:*\nLISTEN 0 4096 [::]:8080 [::]:*\n"), nil
		}
		return d.hook(c)
	}
	m := newTestApps(t, &fakeRunner{hook: hook})

	err := m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})) // default 8081
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already used by another program")
	assert.Contains(t, err.Error(), "try 8082")
}

func TestWordpressDefaultPortLeavesK3sIngressAlone(t *testing.T) {
	st := appCatalog["wordpress"].settings
	for _, s := range st {
		if s.name == "web_port" {
			assert.Equal(t, "8082", s.def)
		}
	}
}

func TestAppDeployDoesNotHoldTheLockOnAHungDocker(t *testing.T) {
	release := make(chan struct{})
	r := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		if c.name == "docker" && len(c.args) > 0 && c.args[0] == "inspect" {
			<-release
			return []byte("No such object"), errors.New("exit 1")
		}
		return nil, nil
	}}
	m := newTestApps(t, r)
	done := make(chan error, 1)
	go func() { done <- m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})) }()

	// While docker inspect hangs, the manager still answers and shows the app as busy.
	require.Eventually(t, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.calls) > 0 }, 2*time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		st, err := m.Status(context.Background(), "pihole")
		return err == nil && st.Phase == pb.AppPhase_APP_PHASE_DEPLOYING
	}, 2*time.Second, 5*time.Millisecond)
	assert.Error(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})), "a second deploy is refused while one is checking")
	close(release)
	require.NoError(t, <-done)
	m.Wait()
}

func TestEnsureDockerInstallsOnceWhenAppsDeployTogether(t *testing.T) {
	var mu sync.Mutex
	installed, installs := false, 0
	r := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case c.name == "docker" && c.args[0] == "--version":
			if installed {
				return nil, nil
			}
			return nil, errors.New("not found")
		case c.name == "sh":
			installs++
			installed = true
		}
		return nil, nil
	}}
	m := newTestApps(t, r)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = m.ensureDocker(context.Background()) }()
	}
	wg.Wait()
	assert.Equal(t, 1, installs)
}

// A docker that cannot answer is not the same as a container that is absent:
// nothing is deployed, and nothing existing is removed, on a guess.
func TestAppDeployRefusedWhenDockerCannotAnswer(t *testing.T) {
	r := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		if c.name == "docker" && len(c.args) > 0 && c.args[0] == "inspect" {
			return []byte("Cannot connect to the Docker daemon"), errors.New("exit 1")
		}
		return nil, nil
	}}
	m := newTestApps(t, r)
	err := m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not check")
	for _, c := range r.calls {
		assert.NotContains(t, c.args, "run")
		assert.NotContains(t, c.args, "rm")
	}
	// The reservation was given back.
	st, _ := m.Status(context.Background(), "pihole")
	assert.NotEqual(t, pb.AppPhase_APP_PHASE_DEPLOYING, st.Phase)
}

func TestAppDeployDoesNotRemoveAContainerItDidNotCreate(t *testing.T) {
	d := &dockerState{hasDocker: true, runErr: errors.New("exit 125")}
	r := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		if c.name == "docker" && c.args[0] == "run" {
			return []byte("Conflict. The container name \"/pihole\" is already in use by container \"abc123\". You have to remove it"), errors.New("exit 125")
		}
		return d.hook(c)
	}}
	m := newTestApps(t, r)
	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	m.Wait()
	for _, c := range r.calls {
		assert.NotEqual(t, "rm", c.args[0], "someone else's container is left alone")
	}
}

func TestAppDeployRemovesItsContainerAfterAPortError(t *testing.T) {
	d := &dockerState{hasDocker: true}
	r := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		if c.name == "docker" && c.args[0] == "run" {
			return []byte("Error response from daemon: driver failed: Bind for 0.0.0.0:80 failed: listen tcp4 0.0.0.0:80: bind: address already in use"), errors.New("exit 125")
		}
		return d.hook(c)
	}}
	m := newTestApps(t, r)
	require.NoError(t, m.Deploy(piholeRequest(map[string]string{"password": "s3cr3tpass"})))
	m.Wait()
	removed := false
	for _, c := range r.calls {
		if c.name == "docker" && c.args[0] == "rm" {
			removed = true
			assert.Contains(t, c.args, "-f")
		}
	}
	assert.True(t, removed, "the half-created container is removed so a retry can work")
}

// The monitoring apps have no login (or are for the node's network), so they
// listen on the node's own address by default and not on every interface.
func TestMonitoringAppsListenOnTheNodesOwnAddressByDefault(t *testing.T) {
	prom := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1:19100"}})
	assert.Contains(t, strings.Join(prom.args, " "), "-p 192.168.4.20:9090:9090/tcp")
	graf := deployedRun(t, &pb.DeployAppRequest{App: "grafana", Settings: map[string]string{"prometheus_url": "http://10.0.0.1:9090", "password": "grafpass12"}})
	assert.Contains(t, strings.Join(graf.args, " "), "-p 192.168.4.20:3000:3000/tcp")
	exp := deployedRun(t, &pb.DeployAppRequest{App: "nodeexporter"})
	assert.Contains(t, strings.Join(exp.args, " "), "--web.listen-address=192.168.4.20:19100")
}

func TestMonitoringBindAddressChoices(t *testing.T) {
	targets := map[string]string{"targets": "10.0.0.1:19100"}
	all := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1:19100", "bind_address": "all"}})
	assert.Contains(t, strings.Join(all.args, " "), "-p 9090:9090/tcp", "all keeps the old behaviour")
	exp := deployedRun(t, &pb.DeployAppRequest{App: "nodeexporter", Settings: map[string]string{"bind_address": "all"}})
	assert.Contains(t, strings.Join(exp.args, " "), "--web.listen-address=:19100")
	local := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": targets["targets"], "bind_address": "127.0.0.1"}})
	assert.Contains(t, strings.Join(local.args, " "), "-p 127.0.0.1:9090:9090/tcp")
	v6 := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": targets["targets"], "bind_address": "::1"}})
	assert.Contains(t, strings.Join(v6.args, " "), "-p [::1]:9090:9090/tcp")

	m := newTestApps(t, &fakeRunner{})
	var invalid invalidAppError
	targets["bind_address"] = "lan; rm -rf /"
	require.ErrorAs(t, m.Deploy(&pb.DeployAppRequest{App: "prometheus", Settings: targets}), &invalid)
}

func TestMonitoringAppsRunAsOrdinaryUsers(t *testing.T) {
	prom := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1:19100"}})
	assert.Contains(t, strings.Join(prom.args, " "), "--user 65534")
	assert.NotContains(t, strings.Join(prom.args, " "), "--user 0")
	graf := deployedRun(t, &pb.DeployAppRequest{App: "grafana", Settings: map[string]string{"prometheus_url": "http://10.0.0.1:9090", "password": "grafpass12"}})
	assert.Contains(t, strings.Join(graf.args, " "), "--user 472")
	assert.NotContains(t, strings.Join(graf.args, " "), "--user 0")
}

func TestHandOverGivesTheDataDirectoryToTheUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing owners needs root")
	}
	dir := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "wal"), 0o750)) // as an earlier root deploy left it
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wal", "00000001"), []byte("x"), 0o640))
	require.NoError(t, handOver(dir, 65534))
	for _, p := range []string{dir, filepath.Join(dir, "wal"), filepath.Join(dir, "wal", "00000001")} {
		fi, err := os.Lstat(p)
		require.NoError(t, err)
		assert.Equal(t, uint32(65534), fi.Sys().(*syscall.Stat_t).Uid, p)
	}
}

// The address an app listens on is recorded on its container and shown in its status.
func TestMonitoringAppsRecordWhereTheyListen(t *testing.T) {
	prom := deployedRun(t, &pb.DeployAppRequest{App: "prometheus", Settings: map[string]string{"targets": "10.0.0.1:19100"}})
	assert.Contains(t, strings.Join(prom.args, " "), "--label pi-controller.bind=192.168.4.20")
	all := deployedRun(t, &pb.DeployAppRequest{App: "nodeexporter", Settings: map[string]string{"bind_address": "all"}})
	assert.Contains(t, strings.Join(all.args, " "), "--label pi-controller.bind=all")
}

func TestStatusSaysWhereAnAppListens(t *testing.T) {
	for bind, want := range map[string]string{
		"192.168.4.20": "Listening on 192.168.4.20 only.",
		"all":          "Listening on every network interface.",
		"":             "", // deployed before the setting: nothing is claimed
	} {
		d := &dockerState{hasDocker: true, exists: true, status: "running", bind: bind}
		m := newTestApps(t, &fakeRunner{hook: d.hook})
		st, err := m.Status(context.Background(), "prometheus")
		require.NoError(t, err)
		assert.Equal(t, want, st.Message, bind)
	}
	d := &dockerState{hasDocker: true, exists: true, status: "exited", bind: "192.168.4.20"}
	st, err := newTestApps(t, &fakeRunner{hook: d.hook}).Status(context.Background(), "prometheus")
	require.NoError(t, err)
	assert.Empty(t, st.Message, "a stopped app is not described as listening")
}

// Every app image is pinned to the multi-arch index digest, with the readable
// tag kept beside it, so a node pulls exactly what was tested whatever its CPU
// (the index lists arm and x86), and a moved tag cannot change what is run.
func TestEveryAppImageIsPinnedToAnIndexDigest(t *testing.T) {
	pinned := regexp.MustCompile(`^[a-z0-9./_-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`)
	for name, spec := range appCatalog {
		assert.Regexp(t, pinned, spec.image, name)
	}
}

// The site's address comes from each request, never from the address the setup was finished through (127.0.0.1).
func TestDeployWordPressTakesItsAddressFromTheRequest(t *testing.T) {
	run := deployedRun(t, &pb.DeployAppRequest{App: "wordpress", Settings: map[string]string{
		"db_host": "192.168.1.50", "db_password": "s3cr3tpass", "web_port": "8080"}})
	var extra string
	for _, a := range run.args {
		if v, ok := strings.CutPrefix(a, "WORDPRESS_CONFIG_EXTRA="); ok {
			extra = v
		}
	}
	require.NotEmpty(t, extra)
	assert.Contains(t, extra, "define('WP_HOME'")
	assert.Contains(t, extra, "define('WP_SITEURL'")
	assert.Contains(t, extra, "$_SERVER['HTTP_HOST']")
	assert.NotContains(t, extra, "127.0.0.1")
	assert.NotContains(t, strings.Join(run.args, " "), "s3cr3tpass")
}
