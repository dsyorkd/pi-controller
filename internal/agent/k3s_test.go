package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type runCall struct {
	env  []string
	name string
	args []string
}

// fakeRunner records calls and runs a hook that can stand in for the install
// script by creating the files the real one would.
type fakeRunner struct {
	mu    sync.Mutex
	calls []runCall
	hook  func(c runCall) ([]byte, error)
	block chan struct{}
}

func (f *fakeRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	c := runCall{env: env, name: name, args: args}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	if f.hook != nil {
		return f.hook(c)
	}
	return nil, nil
}

func (f *fakeRunner) installCall(t *testing.T) runCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.name == "sh" && len(c.args) > 1 {
			return c
		}
	}
	t.Fatal("install script was not run")
	return runCall{}
}

func newTestK3s(t *testing.T, runner *fakeRunner) (*K3sManager, K3sPaths) {
	t.Helper()
	dir := t.TempDir()
	paths := K3sPaths{
		Binary:          filepath.Join(dir, "k3s"),
		ServerUnit:      filepath.Join(dir, "k3s.service"),
		AgentUnit:       filepath.Join(dir, "k3s-agent.service"),
		NodeToken:       filepath.Join(dir, "node-token"),
		Kubeconfig:      filepath.Join(dir, "k3s.yaml"),
		UninstallServer: filepath.Join(dir, "k3s-uninstall.sh"),
		UninstallAgent:  filepath.Join(dir, "k3s-agent-uninstall.sh"),
		ScriptDir:       dir,
	}
	m := NewK3sManager(logger.Default())
	m.paths = paths
	m.runner = runner
	m.units = installUnits{}
	m.script = func(string) ([]byte, error) { return []byte("#!/bin/sh\n"), nil }
	return m, paths
}

func touch(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestK3sInstallValidation(t *testing.T) {
	m, _ := newTestK3s(t, &fakeRunner{})
	cases := map[string]*pb.InstallK3SRequest{
		"no role":               {},
		"bad version":           {Role: pb.K3SRole_K3S_ROLE_SERVER, Version: "latest; rm -rf /"},
		"agent without server":  {Role: pb.K3SRole_K3S_ROLE_AGENT, Token: "abc"},
		"agent with http url":   {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "http://10.0.0.5:6443", Token: "abc"},
		"agent with url creds":  {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://u:p@10.0.0.5:6443", Token: "abc"},
		"agent with url path":   {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443/x", Token: "abc"},
		"agent without token":   {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443"},
		"token with whitespace": {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443", Token: "a b"},
		"token with newline":    {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443", Token: "a\nINSTALL_K3S_EXEC=x"},
		"cluster init on agent": {Role: pb.K3SRole_K3S_ROLE_AGENT, ClusterInit: true, ServerUrl: "https://10.0.0.5:6443", Token: "abc"},
		"cluster init and join": {Role: pb.K3SRole_K3S_ROLE_SERVER, ClusterInit: true, ServerUrl: "https://10.0.0.5:6443", Token: "abc"},
		"server join no token":  {Role: pb.K3SRole_K3S_ROLE_SERVER, ServerUrl: "https://10.0.0.5:6443"},
		"server join http url":  {Role: pb.K3SRole_K3S_ROLE_SERVER, ServerUrl: "http://10.0.0.5:6443", Token: "abc"},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, m.Install(req))
		})
	}
}

func TestK3sInstallServer(t *testing.T) {
	var paths K3sPaths
	runner := &fakeRunner{}
	runner.hook = func(c runCall) ([]byte, error) {
		if c.name == "sh" {
			// Stand in for the install script
			touch(t, paths.Binary, "")
			touch(t, paths.ServerUnit, "")
			touch(t, paths.NodeToken, "K10token::server:abc\n")
			touch(t, paths.Kubeconfig, "server: https://127.0.0.1:6443\n")
			return nil, nil
		}
		return []byte("k3s version v1.31.4+k3s1 (abc)\n"), nil
	}
	m, p := newTestK3s(t, runner)
	paths = p

	require.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, Version: "v1.31.4+k3s1"}))
	m.Wait()

	call := runner.installCall(t)
	assert.Contains(t, call.env, "INSTALL_K3S_VERSION=v1.31.4+k3s1")
	assert.Contains(t, call.env, "INSTALL_K3S_SKIP_SELINUX_RPM=false", "K3s's own SELinux policy is never skipped")
	assert.Contains(t, call.env, "INSTALL_K3S_SELINUX_WARN=false", "a missing policy stops the install, it is not waved through")
	assert.Equal(t, "server", call.args[len(call.args)-1])

	st := m.Status(context.Background(), false)
	assert.Equal(t, pb.K3SPhase_K3S_PHASE_INSTALLED, st.Phase)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_SERVER, st.Role)
	assert.Equal(t, "v1.31.4+k3s1", st.Version)
	assert.Empty(t, st.NodeToken, "credentials only when asked for")
	assert.Empty(t, st.Kubeconfig)
	assert.False(t, st.JoinKnown, "the service file here says neither how the server joined")

	touch(t, paths.ServerUnit, "ExecStart=/usr/local/bin/k3s \\\n    server \\\n    '--cluster-init' \\\n")
	st = m.Status(context.Background(), false)
	assert.True(t, st.ClusterInit)
	assert.True(t, st.JoinKnown)
	touch(t, paths.ServerUnit, "ExecStart=/usr/local/bin/k3s \\\n    server \\\n")
	touch(t, paths.ServerUnit+".env", "K3S_URL=https://10.0.0.2:6443\nK3S_TOKEN=K10x\n")
	st = m.Status(context.Background(), false)
	assert.False(t, st.ClusterInit)
	assert.True(t, st.JoinKnown)

	st = m.Status(context.Background(), true)
	assert.Equal(t, "K10token::server:abc", st.NodeToken)
	assert.Contains(t, st.Kubeconfig, "127.0.0.1:6443")

	// Installing again is refused while K3s is present
	assert.Error(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
}

func TestK3sMultiServerModes(t *testing.T) {
	run := func(req *pb.InstallK3SRequest) runCall {
		var paths K3sPaths
		runner := &fakeRunner{}
		runner.hook = func(c runCall) ([]byte, error) {
			if c.name == "sh" {
				touch(t, paths.Binary, "")
				touch(t, paths.ServerUnit, "")
			}
			return nil, nil
		}
		m, p := newTestK3s(t, runner)
		paths = p
		require.NoError(t, m.Install(req))
		m.Wait()
		return runner.installCall(t)
	}

	first := run(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, ClusterInit: true})
	assert.Equal(t, []string{"server", "--cluster-init"}, first.args[len(first.args)-2:])
	for _, e := range first.env {
		assert.NotContains(t, e, "K3S_URL", "the first server joins nothing")
	}

	extra := run(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER, ServerUrl: "https://10.0.0.5:6443", Token: "s3cr3t"})
	assert.Contains(t, extra.env, "K3S_URL=https://10.0.0.5:6443")
	assert.Contains(t, extra.env, "K3S_TOKEN=s3cr3t")
	assert.Equal(t, "server", extra.args[len(extra.args)-1])
	assert.NotContains(t, strings.Join(extra.args, " "), "s3cr3t")
	assert.NotContains(t, strings.Join(extra.args, " "), "--cluster-init")
}

func TestK3sAgentTokenStaysOutOfArguments(t *testing.T) {
	var paths K3sPaths
	runner := &fakeRunner{}
	runner.hook = func(c runCall) ([]byte, error) {
		if c.name == "sh" {
			touch(t, paths.Binary, "")
			touch(t, paths.AgentUnit, "")
		}
		return nil, nil
	}
	m, p := newTestK3s(t, runner)
	paths = p

	require.NoError(t, m.Install(&pb.InstallK3SRequest{
		Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443", Token: "s3cr3t-token",
	}))
	m.Wait()

	call := runner.installCall(t)
	assert.Contains(t, call.env, "K3S_URL=https://10.0.0.5:6443")
	assert.Contains(t, call.env, "K3S_TOKEN=s3cr3t-token")
	assert.NotContains(t, strings.Join(call.args, " "), "s3cr3t-token")
	assert.Equal(t, "agent", call.args[len(call.args)-1])

	st := m.Status(context.Background(), true)
	assert.Equal(t, pb.K3SRole_K3S_ROLE_AGENT, st.Role)
	assert.Empty(t, st.NodeToken, "a worker has no node token to give out")
}

func TestK3sInstallFailureIsReported(t *testing.T) {
	runner := &fakeRunner{hook: func(c runCall) ([]byte, error) {
		return []byte("curl: (6) could not resolve host"), errors.New("exit status 6")
	}}
	m, _ := newTestK3s(t, runner)

	require.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
	m.Wait()

	st := m.Status(context.Background(), false)
	assert.Equal(t, pb.K3SPhase_K3S_PHASE_FAILED, st.Phase)
	assert.Contains(t, st.Message, "could not resolve host")

	// A failed install can be retried
	runner.hook = nil
	assert.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
	m.Wait()
}

func TestK3sRejectsConcurrentOperations(t *testing.T) {
	runner := &fakeRunner{block: make(chan struct{})}
	m, _ := newTestK3s(t, runner)

	require.NoError(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
	assert.Equal(t, pb.K3SPhase_K3S_PHASE_INSTALLING, m.Status(context.Background(), false).Phase)
	assert.Error(t, m.Install(&pb.InstallK3SRequest{Role: pb.K3SRole_K3S_ROLE_SERVER}))
	assert.Error(t, m.Uninstall())

	close(runner.block)
	m.Wait()
}

func TestK3sUninstallUsesTheRightScript(t *testing.T) {
	for _, tc := range []struct {
		name string
		unit func(K3sPaths) string
		want func(K3sPaths) string
	}{
		{"server", func(p K3sPaths) string { return p.ServerUnit }, func(p K3sPaths) string { return p.UninstallServer }},
		{"agent", func(p K3sPaths) string { return p.AgentUnit }, func(p K3sPaths) string { return p.UninstallAgent }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{}
			m, p := newTestK3s(t, runner)
			touch(t, p.Binary, "")
			touch(t, tc.unit(p), "")

			runner.hook = func(c runCall) ([]byte, error) {
				if c.name == "sh" {
					os.Remove(p.Binary)
					os.Remove(tc.unit(p))
				}
				return nil, nil
			}
			require.NoError(t, m.Uninstall())
			m.Wait()

			runner.mu.Lock()
			last := runner.calls[len(runner.calls)-1]
			runner.mu.Unlock()
			assert.Equal(t, []string{tc.want(p)}, last.args)
			assert.Equal(t, pb.K3SPhase_K3S_PHASE_NOT_INSTALLED, m.Status(context.Background(), false).Phase)
		})
	}

	m, _ := newTestK3s(t, &fakeRunner{})
	assert.Error(t, m.Uninstall(), "nothing to uninstall")
}

func TestParseK3sVersion(t *testing.T) {
	assert.Equal(t, "v1.31.4+k3s1", parseK3sVersion("k3s version v1.31.4+k3s1 (abc123)\ngo version go1.22"))
	assert.Equal(t, "", parseK3sVersion("something else"))
}

func TestK3sServerNetworkFlags(t *testing.T) {
	var paths K3sPaths
	runner := &fakeRunner{}
	runner.hook = func(c runCall) ([]byte, error) {
		if c.name == "sh" {
			touch(t, paths.Binary, "")
			touch(t, paths.ServerUnit, "")
		}
		return nil, nil
	}
	m, p := newTestK3s(t, runner)
	paths = p
	require.NoError(t, m.Install(&pb.InstallK3SRequest{
		Role: pb.K3SRole_K3S_ROLE_SERVER, ClusterInit: true,
		ClusterCidr: "10.50.0.0/16", ServiceCidr: "10.51.0.0/16", ClusterDns: "10.51.0.10",
		FlannelBackend: "none", TlsSan: []string{"k8s.home.lan"},
	}))
	m.Wait()
	args := strings.Join(runner.installCall(t).args, " ")
	for _, want := range []string{"--cluster-cidr=10.50.0.0/16", "--service-cidr=10.51.0.0/16", "--cluster-dns=10.51.0.10",
		"--flannel-backend=none", "--disable-network-policy", "--tls-san=k8s.home.lan"} {
		assert.Contains(t, args, want)
	}
}

func TestK3sNetworkValidation(t *testing.T) {
	srv := pb.K3SRole_K3S_ROLE_SERVER
	bad := map[string]*pb.InstallK3SRequest{
		"cidr":          {Role: srv, ClusterCidr: "10.50.0.1/16"},
		"ipv6":          {Role: srv, ServiceCidr: "fd00::/64"},
		"dns":           {Role: srv, ClusterDns: "nope"},
		"backend":       {Role: srv, FlannelBackend: "x --y"},
		"san injection": {Role: srv, TlsSan: []string{"a --disable=coredns"}},
		"agent role":    {Role: pb.K3SRole_K3S_ROLE_AGENT, ServerUrl: "https://10.0.0.5:6443", Token: "abc", ClusterCidr: "10.50.0.0/16"},
	}
	for name, req := range bad {
		assert.Error(t, validateInstall(req), name)
	}
}
