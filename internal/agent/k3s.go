package agent

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	k3sInstallTimeout = 15 * time.Minute
)

// k3sVersionPattern matches release tags such as v1.31.4+k3s1.
var k3sVersionPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?\+k3s\d+$`)

// k3sTokenPattern limits tokens to printable characters with no whitespace, so
// a token can never smuggle extra shell syntax or environment entries.
var k3sTokenPattern = regexp.MustCompile(`^[\x21-\x7e]{1,512}$`)

// CommandRunner runs a command with extra environment entries and returns its
// combined output.
type CommandRunner interface {
	Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(childEnv(os.Environ()), env...)
	stop := processGroupKill(ctx, cmd)
	defer stop()
	return cmd.CombinedOutput()
}

// childEnvKeys are the only variables a downloaded installer or a container
// tool inherits. The agent's own environment can hold its token, the JWT
// secret or the admin password, which third-party scripts have no use for.
var childEnvKeys = map[string]bool{
	"PATH": true, "HOME": true, "LANG": true, "TZ": true, "TERM": true, "USER": true, "LOGNAME": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "XDG_RUNTIME_DIR": true,
}

// childEnv keeps the allowed variables (and any LC_*) from environ.
func childEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if ok && (childEnvKeys[key] || strings.HasPrefix(key, "LC_")) {
			out = append(out, kv)
		}
	}
	return out
}

// K3sPaths are the files the manager inspects. They are fields so tests can
// point them at a temporary directory.
type K3sPaths struct {
	Binary           string // installed k3s binary
	ServerUnit       string // systemd unit present on servers
	AgentUnit        string // systemd unit present on workers
	NodeToken        string // server's node token
	Kubeconfig       string // server's kubeconfig
	ConfigDir        string // K3s's own config folder (config.yaml and config.yaml.d); how a server was set up may be written there
	UninstallServer  string
	UninstallAgent   string
	ScriptDir        string // where the downloaded install script is written
	InstallScriptURL string
}

// DefaultK3sPaths returns where the official install script puts things.
func DefaultK3sPaths() K3sPaths {
	return K3sPaths{
		Binary:          "/usr/local/bin/k3s",
		ServerUnit:      "/etc/systemd/system/k3s.service",
		AgentUnit:       "/etc/systemd/system/k3s-agent.service",
		NodeToken:       "/var/lib/rancher/k3s/server/node-token",
		Kubeconfig:      "/etc/rancher/k3s/k3s.yaml",
		ConfigDir:       "/etc/rancher/k3s",
		UninstallServer: "/usr/local/bin/k3s-uninstall.sh",
		UninstallAgent:  "/usr/local/bin/k3s-agent-uninstall.sh",
		ScriptDir:       os.TempDir(),
	}
}

// K3sManager installs, removes and reports on K3s on this node. Install and
// uninstall run in the background so a controller call returns at once.
type K3sManager struct {
	logger  logger.Interface
	paths   K3sPaths
	runner  CommandRunner
	script  func(name string) ([]byte, error)
	timeout time.Duration
	// units runs the install script in a unit of its own, when this node has systemd.
	units installUnits

	mu      sync.Mutex
	busy    pb.K3SPhase // INSTALLING, UNINSTALLING or unspecified
	failure string      // message from the last failed operation
	role    pb.K3SRole  // role being installed
	done    chan struct{}
}

// NewK3sManager creates a manager that uses the real filesystem and shell.
func NewK3sManager(log logger.Interface) *K3sManager {
	return &K3sManager{
		logger:  log.WithField("component", "k3s"),
		paths:   DefaultK3sPaths(),
		runner:  execRunner{},
		script:  installScript,
		timeout: k3sInstallTimeout,
		units:   defaultInstallUnits,
	}
}

// Install starts installing K3s in the background. It returns an error for a
// request that is invalid or that conflicts with work already in progress.
func (m *K3sManager) Install(req *pb.InstallK3SRequest) error {
	if err := validateInstall(req); err != nil {
		return err
	}

	endInstaller, err := beginInstaller()
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			endInstaller()
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy != pb.K3SPhase_K3S_PHASE_UNSPECIFIED {
		return fmt.Errorf("a K3s operation is already in progress")
	}
	if m.installedRoleLocked() != pb.K3SRole_K3S_ROLE_UNSPECIFIED {
		return fmt.Errorf("K3s is already installed; uninstall it first")
	}

	m.busy = pb.K3SPhase_K3S_PHASE_INSTALLING
	m.role = req.Role
	m.failure = ""
	m.done = make(chan struct{})
	started = true
	go m.runInstall(req, m.done, endInstaller)
	return nil
}

func validateInstall(req *pb.InstallK3SRequest) error {
	if req.Role != pb.K3SRole_K3S_ROLE_SERVER && req.Role != pb.K3SRole_K3S_ROLE_AGENT {
		return fmt.Errorf("role must be server or agent")
	}
	if req.Version != "" && !k3sVersionPattern.MatchString(req.Version) {
		return fmt.Errorf("version %q is not a K3s release such as v1.31.4+k3s1", req.Version)
	}
	if req.ClusterInit && req.Role != pb.K3SRole_K3S_ROLE_SERVER {
		return fmt.Errorf("cluster_init applies to the server role only")
	}
	if req.ClusterInit && req.ServerUrl != "" {
		return fmt.Errorf("cluster_init starts a new cluster and cannot be combined with server_url")
	}
	if err := validateNetwork(req); err != nil {
		return err
	}
	// Agents always join a server; a server joins one only when adding to a multi-server cluster.
	if req.Role == pb.K3SRole_K3S_ROLE_AGENT || req.ServerUrl != "" {
		u, err := url.Parse(req.ServerUrl)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" && u.Path != "/" {
			return fmt.Errorf("server_url must be an https URL such as https://10.0.0.5:6443")
		}
		if !k3sTokenPattern.MatchString(req.Token) {
			return fmt.Errorf("token is required and must be printable text without spaces")
		}
	}
	return nil
}

var tlsSANPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.:-]{0,251}[A-Za-z0-9])?$`)

// validateNetwork checks the networking fields of a server install request.
// The controller validates them too; the agent never trusts the caller to have.
func validateNetwork(req *pb.InstallK3SRequest) error {
	hasAny := req.ClusterCidr != "" || req.ServiceCidr != "" || req.ClusterDns != "" || req.FlannelBackend != "" || len(req.TlsSan) > 0
	if !hasAny {
		return nil
	}
	if req.Role != pb.K3SRole_K3S_ROLE_SERVER {
		return fmt.Errorf("network settings apply to the server role only")
	}
	for name, v := range map[string]string{"cluster_cidr": req.ClusterCidr, "service_cidr": req.ServiceCidr} {
		if v == "" {
			continue
		}
		if p, err := netip.ParsePrefix(v); err != nil || !p.Addr().Is4() || p.Masked().Addr() != p.Addr() {
			return fmt.Errorf("%s %q must be an IPv4 network such as 10.42.0.0/16", name, v)
		}
	}
	if req.ClusterDns != "" {
		if a, err := netip.ParseAddr(req.ClusterDns); err != nil || !a.Is4() {
			return fmt.Errorf("cluster_dns %q must be an IPv4 address", req.ClusterDns)
		}
	}
	switch req.FlannelBackend {
	case "", "vxlan", "host-gw", "wireguard-native", "none":
	default:
		return fmt.Errorf("flannel_backend %q must be vxlan, host-gw, wireguard-native or none", req.FlannelBackend)
	}
	for _, san := range req.TlsSan {
		if !tlsSANPattern.MatchString(san) {
			return fmt.Errorf("tls_san %q is not a valid name or address", san)
		}
	}
	return nil
}

// networkArgs turns validated networking fields into K3s server flags.
func networkArgs(req *pb.InstallK3SRequest) []string {
	var a []string
	add := func(flag, v string) {
		if v != "" {
			a = append(a, flag+"="+v)
		}
	}
	add("--cluster-cidr", req.ClusterCidr)
	add("--service-cidr", req.ServiceCidr)
	add("--cluster-dns", req.ClusterDns)
	add("--flannel-backend", req.FlannelBackend)
	if req.FlannelBackend == "none" {
		// Without Flannel nothing enforces network policies either; the CNI the user installs does.
		a = append(a, "--disable-network-policy")
	}
	for _, san := range req.TlsSan {
		add("--tls-san", san)
	}
	return a
}

func (m *K3sManager) runInstall(req *pb.InstallK3SRequest, done chan struct{}, endInstaller func()) {
	defer close(done)
	defer endInstaller()
	err := m.install(req)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy = pb.K3SPhase_K3S_PHASE_UNSPECIFIED
	if err != nil {
		m.failure = err.Error()
		m.logger.WithError(err).Error("K3s install failed")
		return
	}
	m.logger.Info("K3s installed")
}

func (m *K3sManager) install(req *pb.InstallK3SRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	defer cancel()

	script, err := m.script(k3sInstallScript)
	if err != nil {
		return fmt.Errorf("install script: %w", err)
	}
	dir, err := m.units.scriptDir(m.paths.ScriptDir)
	if err != nil {
		return fmt.Errorf("write install script: %w", err)
	}
	f, err := os.CreateTemp(dir, "k3s-install-*.sh")
	if err != nil {
		return fmt.Errorf("write install script: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(script); err != nil {
		f.Close()
		return fmt.Errorf("write install script: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write install script: %w", err)
	}

	// The token travels in the environment, never on the command line.
	// SELinux stays on. The install script puts K3s's own policy package on a node that has SELinux, unless these two
	// variables say otherwise, and a node's own environment would reach it: so they are set here, to the safe values.
	env := []string{"INSTALL_K3S_SKIP_SELINUX_RPM=false", "INSTALL_K3S_SELINUX_WARN=false"}
	if req.Version != "" {
		env = append(env, "INSTALL_K3S_VERSION="+req.Version)
	}
	args := []string{f.Name()}
	switch {
	case req.Role == pb.K3SRole_K3S_ROLE_AGENT:
		env = append(env, "K3S_URL="+req.ServerUrl, "K3S_TOKEN="+req.Token)
		args = append(args, "agent")
	case req.ServerUrl != "": // an extra server joining a multi-server cluster
		env = append(env, "K3S_URL="+req.ServerUrl, "K3S_TOKEN="+req.Token)
		args = append(args, "server")
	case req.ClusterInit: // the first server of a multi-server cluster
		args = append(args, "server", "--cluster-init")
	default:
		args = append(args, "server")
	}

	if req.Role == pb.K3SRole_K3S_ROLE_SERVER {
		args = append(args, networkArgs(req)...)
	}

	// An install script runs package managers: on a timeout it is asked to stop
	// (SIGTERM) and left to finish its step, not killed in the middle of a package.
	out, err := m.units.run(ctx, m.runner, "k3s", env, args)
	if err != nil {
		return fmt.Errorf("install script failed: %w: %s", err, tail(string(out)))
	}
	return nil
}

// Uninstall removes K3s in the background.
func (m *K3sManager) Uninstall() error {
	endInstaller, err := beginInstaller()
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			endInstaller()
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy != pb.K3SPhase_K3S_PHASE_UNSPECIFIED {
		return fmt.Errorf("a K3s operation is already in progress")
	}
	if m.units.available != nil && m.units.available() && installUnitActive(context.Background(), m.runner, "k3s") {
		// An install that outlived an agent restart is still running in its own unit.
		return fmt.Errorf("a K3s install is still running; wait for it to finish")
	}
	role := m.installedRoleLocked()
	if role == pb.K3SRole_K3S_ROLE_UNSPECIFIED {
		return fmt.Errorf("K3s is not installed")
	}

	script := m.paths.UninstallServer
	if role == pb.K3SRole_K3S_ROLE_AGENT {
		script = m.paths.UninstallAgent
	}
	m.busy = pb.K3SPhase_K3S_PHASE_UNINSTALLING
	m.failure = ""
	m.done = make(chan struct{})
	started = true
	go func(done chan struct{}) {
		defer close(done)
		defer endInstaller()
		ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
		defer cancel()
		out, err := m.runner.Run(withStopGrace(ctx, killGraceDefault), nil, "sh", script)

		m.mu.Lock()
		defer m.mu.Unlock()
		m.busy = pb.K3SPhase_K3S_PHASE_UNSPECIFIED
		if err != nil {
			m.failure = fmt.Sprintf("uninstall failed: %v: %s", err, tail(string(out)))
			m.logger.WithError(err).Error("K3s uninstall failed")
		}
	}(m.done)
	return nil
}

// installedRoleLocked reports the role of an installed K3s, judged by the
// systemd unit the installer wrote, or unspecified when nothing is installed.
func (m *K3sManager) installedRoleLocked() pb.K3SRole {
	if _, err := os.Stat(m.paths.Binary); err != nil {
		return pb.K3SRole_K3S_ROLE_UNSPECIFIED
	}
	if _, err := os.Stat(m.paths.ServerUnit); err == nil {
		return pb.K3SRole_K3S_ROLE_SERVER
	}
	if _, err := os.Stat(m.paths.AgentUnit); err == nil {
		return pb.K3SRole_K3S_ROLE_AGENT
	}
	return pb.K3SRole_K3S_ROLE_UNSPECIFIED
}

// Status reports the node's K3s state. Credentials are included only for an
// installed server and only when asked for.
func (m *K3sManager) Status(ctx context.Context, includeCredentials bool) *pb.GetK3SStatusResponse {
	m.mu.Lock()
	busy, failure, installing := m.busy, m.failure, m.role
	role := m.installedRoleLocked()
	m.mu.Unlock()

	resp := &pb.GetK3SStatusResponse{Message: failure}
	if busy == pb.K3SPhase_K3S_PHASE_UNSPECIFIED && m.units.available != nil && m.units.available() && installUnitActive(ctx, m.runner, "k3s") {
		// The agent was restarted while the installer, which runs in a unit of its own, carried on.
		busy = pb.K3SPhase_K3S_PHASE_INSTALLING
		installing = role
	}
	switch {
	case busy == pb.K3SPhase_K3S_PHASE_INSTALLING:
		resp.Phase, resp.Role = busy, installing
		return resp
	case busy == pb.K3SPhase_K3S_PHASE_UNINSTALLING:
		resp.Phase, resp.Role = busy, role
		return resp
	case role == pb.K3SRole_K3S_ROLE_UNSPECIFIED && failure != "":
		resp.Phase = pb.K3SPhase_K3S_PHASE_FAILED
		return resp
	case role == pb.K3SRole_K3S_ROLE_UNSPECIFIED:
		resp.Phase = pb.K3SPhase_K3S_PHASE_NOT_INSTALLED
		return resp
	}

	resp.Phase, resp.Role = pb.K3SPhase_K3S_PHASE_INSTALLED, role
	if out, err := m.runner.Run(ctx, nil, m.paths.Binary, "--version"); err == nil {
		resp.Version = parseK3sVersion(string(out))
	}
	if role == pb.K3SRole_K3S_ROLE_SERVER {
		resp.ClusterInit, resp.JoinKnown = serverJoinMode(m.paths.ServerUnit, m.paths.ConfigDir)
	}
	if includeCredentials && role == pb.K3SRole_K3S_ROLE_SERVER {
		if b, err := os.ReadFile(m.paths.NodeToken); err == nil {
			resp.NodeToken = strings.TrimSpace(string(b))
		}
		if b, err := os.ReadFile(m.paths.Kubeconfig); err == nil {
			resp.Kubeconfig = string(b)
		}
	}
	return resp
}

// serverJoinMode reads how a server was set up: it started the cluster (--cluster-init), or it joined one. The install
// script quotes every argument in the service file and keeps K3S_URL, the address a server joins, in the file beside
// it (k3s.service.env); K3s's own config files can say both too. Only the keys are looked at: the token, which is in
// the same env file, is never read into anything. known is false when nothing says either.
func serverJoinMode(unit, configDir string) (clusterInit, known bool) {
	var init, join bool
	if b, err := os.ReadFile(unit); err == nil {
		for _, f := range strings.FieldsFunc(string(b), func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\\' }) {
			f = strings.Trim(f, `'"`)
			switch {
			case f == "--cluster-init":
				init = true
			case f == "--server" || f == "-s" || strings.HasPrefix(f, "--server="):
				join = true
			}
		}
	}
	join = join || envFileSays(unit+".env", "K3S_URL")
	if configDir != "" {
		files, _ := filepath.Glob(filepath.Join(configDir, "config.yaml.d", "*.yaml"))
		for _, f := range append([]string{filepath.Join(configDir, "config.yaml")}, files...) {
			cinit, cjoin := configSays(f)
			init, join = init || cinit, join || cjoin
		}
	}
	if join {
		return false, true // a server that joins may rejoin
	}
	return init, init
}

// keyValue returns the value of a line "key<sep>value" (quotes stripped), and whether the line has that key.
func keyValue(line, key, sep string) (string, bool) {
	line = strings.TrimSpace(line)
	rest, ok := strings.CutPrefix(line, key+sep)
	if !ok {
		return "", false
	}
	return strings.Trim(strings.TrimSpace(rest), `'"`), true
}

// envFileSays reports whether the file sets key to something. Other lines, the token among them, are not kept.
func envFileSays(path, key string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := keyValue(line, key, "="); ok && v != "" {
			return true
		}
	}
	return false
}

// configSays reads the two keys that matter from a K3s config file: cluster-init: true and server: <url>.
func configSays(path string) (clusterInit, join bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := keyValue(line, "cluster-init", ":"); ok && strings.EqualFold(v, "true") {
			clusterInit = true
		}
		if v, ok := keyValue(line, "server", ":"); ok && v != "" {
			join = true
		}
	}
	return clusterInit, join
}

// parseK3sVersion pulls "v1.31.4+k3s1" out of `k3s --version` output.
func parseK3sVersion(out string) string {
	for _, f := range strings.Fields(out) {
		if k3sVersionPattern.MatchString(f) {
			return f
		}
	}
	return ""
}

// tail keeps the end of command output, where the error usually is.
func tail(s string) string {
	s = strings.TrimSpace(s)
	const max = 500
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}

// Wait blocks until the running operation finishes. It exists for tests.
func (m *K3sManager) Wait() {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}
