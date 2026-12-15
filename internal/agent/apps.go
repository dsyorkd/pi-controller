package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	dockerInstallScriptURL = "https://get.docker.com"
	appOperationTimeout    = 20 * time.Minute
	webPortLabel           = "pi-controller.web-port"
)

var (
	appPasswordPattern = regexp.MustCompile(`^[\x21-\x7e]{8,128}$`)
	appTimezonePattern = regexp.MustCompile(`^[A-Za-z0-9_+\-/]{1,64}$`)
)

// appSpec describes one app the agent knows how to run as a container. The
// catalog is fixed in code, so a controller can never ask for an arbitrary image.
type appSpec struct {
	name      string
	container string
	image     string
	// prepare checks the caller's settings, fills in defaults and returns the
	// docker run arguments, the environment for secrets, and the web port.
	prepare func(settings map[string]string, dataDir string) (args []string, env []string, webPort int, err error)
	// endpoints lists the ports the app listens on for a given web port.
	endpoints func(webPort int) []*pb.AppEndpoint
}

var appCatalog = map[string]*appSpec{
	"pihole": {
		name:      "pihole",
		container: "pihole",
		image:     "pihole/pihole:latest",
		prepare:   preparePihole,
		endpoints: func(web int) []*pb.AppEndpoint {
			return []*pb.AppEndpoint{
				{Name: "web", Port: int32(web), Protocol: "tcp"},
				{Name: "dns", Port: 53, Protocol: "udp"},
				{Name: "dns", Port: 53, Protocol: "tcp"},
			}
		},
	},
}

// preparePihole validates Pi-hole's settings: password (required),
// timezone (default UTC) and web_port (default 8081, so port 80 stays free).
func preparePihole(settings map[string]string, dataDir string) ([]string, []string, int, error) {
	for key := range settings {
		if key != "password" && key != "timezone" && key != "web_port" {
			return nil, nil, 0, fmt.Errorf("unknown setting %q for pihole", key)
		}
	}
	password := settings["password"]
	if !appPasswordPattern.MatchString(password) {
		return nil, nil, 0, fmt.Errorf("password must be 8 to 128 printable characters without spaces")
	}
	tz := settings["timezone"]
	if tz == "" {
		tz = "UTC"
	}
	if !appTimezonePattern.MatchString(tz) {
		return nil, nil, 0, fmt.Errorf("timezone %q is not a valid name such as Europe/London", tz)
	}
	web := 8081
	if v := settings["web_port"]; v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 || p == 53 {
			return nil, nil, 0, fmt.Errorf("web_port must be a port number other than 53")
		}
		web = p
	}
	args := []string{
		"-p", "53:53/tcp", "-p", "53:53/udp",
		"-p", fmt.Sprintf("%d:80/tcp", web),
		"-e", "TZ=" + tz,
		"-e", "FTLCONF_dns_listeningMode=ALL",
		// The password travels in the environment, never on the command line.
		"-e", "FTLCONF_webserver_api_password",
		"-v", filepath.Join(dataDir, "etc-pihole") + ":/etc/pihole",
	}
	return args, []string{"FTLCONF_webserver_api_password=" + password}, web, nil
}

// AppManager deploys and removes catalog apps as Docker containers. Deploy and
// remove run in the background so a controller call returns at once.
type AppManager struct {
	logger  logger.Interface
	runner  CommandRunner
	fetch   func(ctx context.Context, url string) ([]byte, error)
	dataDir string // root for app data, one directory per app
	timeout time.Duration

	mu      sync.Mutex
	busy    map[string]pb.AppPhase
	failure map[string]string
	done    chan struct{}
}

// NewAppManager creates a manager that uses the real shell and filesystem.
func NewAppManager(log logger.Interface) *AppManager {
	return &AppManager{
		logger:  log.WithField("component", "apps"),
		runner:  execRunner{},
		fetch:   httpFetch,
		dataDir: "/var/lib/pi-agent/apps",
		timeout: appOperationTimeout,
		busy:    map[string]pb.AppPhase{},
		failure: map[string]string{},
	}
}

// invalidAppError marks a request the caller got wrong, as opposed to one that
// conflicts with the node's current state.
type invalidAppError struct{ msg string }

func (e invalidAppError) Error() string { return e.msg }

func lookupApp(name string) (*appSpec, error) {
	spec, ok := appCatalog[name]
	if !ok {
		return nil, invalidAppError{fmt.Sprintf("unknown app %q", name)}
	}
	return spec, nil
}

// Deploy starts deploying an app in the background.
func (m *AppManager) Deploy(req *pb.DeployAppRequest) error {
	spec, err := lookupApp(req.App)
	if err != nil {
		return err
	}
	appDir := filepath.Join(m.dataDir, spec.name)
	args, env, web, err := spec.prepare(req.Settings, appDir)
	if err != nil {
		return invalidAppError{err.Error()}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[spec.name] != pb.AppPhase_APP_PHASE_UNSPECIFIED {
		return fmt.Errorf("an operation on %s is already in progress", spec.name)
	}
	if m.existsLocked(spec) {
		return fmt.Errorf("%s is already deployed; remove it first", spec.name)
	}
	m.busy[spec.name] = pb.AppPhase_APP_PHASE_DEPLOYING
	delete(m.failure, spec.name)
	m.done = make(chan struct{})
	go m.runDeploy(spec, appDir, args, env, web, m.done)
	return nil
}

func (m *AppManager) existsLocked(spec *appSpec) bool {
	_, err := m.runner.Run(context.Background(), nil, "docker", "inspect", "-f", "{{.State.Status}}", spec.container)
	return err == nil
}

func (m *AppManager) runDeploy(spec *appSpec, appDir string, args, env []string, web int, done chan struct{}) {
	defer close(done)
	err := m.deploy(spec, appDir, args, env, web)

	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.busy, spec.name)
	if err != nil {
		m.failure[spec.name] = err.Error()
		m.logger.WithError(err).Error("App deploy failed")
		return
	}
	m.logger.WithField("app", spec.name).Info("App deployed")
}

func (m *AppManager) deploy(spec *appSpec, appDir string, args, env []string, web int) error {
	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	defer cancel()

	if err := m.ensureDocker(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	runArgs := []string{
		"run", "-d", "--name", spec.container, "--restart", "unless-stopped",
		"--label", webPortLabel + "=" + strconv.Itoa(web),
	}
	runArgs = append(runArgs, args...)
	runArgs = append(runArgs, spec.image)
	if out, err := m.runner.Run(ctx, env, "docker", runArgs...); err != nil {
		// A failed run can leave a created container behind, which would block a retry.
		_, _ = m.runner.Run(context.Background(), nil, "docker", "rm", "-f", spec.container)
		return fmt.Errorf("docker run failed: %w: %s", err, tail(string(out)))
	}
	return nil
}

// ensureDocker installs Docker with its official convenience script when the
// node does not have it yet.
func (m *AppManager) ensureDocker(ctx context.Context) error {
	if _, err := m.runner.Run(ctx, nil, "docker", "--version"); err == nil {
		return nil
	}
	script, err := m.fetch(ctx, dockerInstallScriptURL)
	if err != nil {
		return fmt.Errorf("download Docker install script: %w", err)
	}
	f, err := os.CreateTemp("", "docker-install-*.sh")
	if err != nil {
		return fmt.Errorf("write Docker install script: %w", err)
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(script)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("write Docker install script: %w", werr)
	}
	if out, err := m.runner.Run(ctx, nil, "sh", f.Name()); err != nil {
		return fmt.Errorf("Docker install failed: %w: %s", err, tail(string(out)))
	}
	return nil
}

// Remove deletes an app's container in the background, and its data when asked.
func (m *AppManager) Remove(req *pb.RemoveAppRequest) error {
	spec, err := lookupApp(req.App)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[spec.name] != pb.AppPhase_APP_PHASE_UNSPECIFIED {
		return fmt.Errorf("an operation on %s is already in progress", spec.name)
	}
	if !m.existsLocked(spec) && !req.DeleteData {
		return fmt.Errorf("%s is not deployed", spec.name)
	}
	m.busy[spec.name] = pb.AppPhase_APP_PHASE_REMOVING
	delete(m.failure, spec.name)
	m.done = make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
		defer cancel()
		err := m.remove(ctx, spec, req.DeleteData)

		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.busy, spec.name)
		if err != nil {
			m.failure[spec.name] = err.Error()
			m.logger.WithError(err).Error("App removal failed")
		}
	}(m.done)
	return nil
}

func (m *AppManager) remove(ctx context.Context, spec *appSpec, deleteData bool) error {
	if out, err := m.runner.Run(ctx, nil, "docker", "rm", "-f", spec.container); err != nil && !strings.Contains(string(out), "No such container") {
		return fmt.Errorf("docker rm failed: %w: %s", err, tail(string(out)))
	}
	if deleteData {
		if err := os.RemoveAll(filepath.Join(m.dataDir, spec.name)); err != nil {
			return fmt.Errorf("delete data: %w", err)
		}
	}
	return nil
}

// Status reports whether the app is deployed and running.
func (m *AppManager) Status(ctx context.Context, name string) (*pb.GetAppStatusResponse, error) {
	spec, err := lookupApp(name)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	busy, failure := m.busy[spec.name], m.failure[spec.name]
	m.mu.Unlock()

	resp := &pb.GetAppStatusResponse{Message: failure, Image: spec.image}
	if busy != pb.AppPhase_APP_PHASE_UNSPECIFIED {
		resp.Phase = busy
		return resp, nil
	}
	format := `{{.State.Status}} {{index .Config.Labels "` + webPortLabel + `"}}`
	out, err := m.runner.Run(ctx, nil, "docker", "inspect", "-f", format, spec.container)
	if err != nil {
		resp.Phase = pb.AppPhase_APP_PHASE_NOT_DEPLOYED
		if failure != "" {
			resp.Phase = pb.AppPhase_APP_PHASE_FAILED
		}
		return resp, nil
	}
	fields := strings.Fields(string(out))
	if len(fields) > 0 && fields[0] == "running" {
		resp.Phase = pb.AppPhase_APP_PHASE_RUNNING
	} else {
		resp.Phase = pb.AppPhase_APP_PHASE_STOPPED
	}
	web := 0
	if len(fields) > 1 {
		web, _ = strconv.Atoi(fields[1])
	}
	resp.Endpoints = spec.endpoints(web)
	return resp, nil
}

// Wait blocks until the running operation finishes. It exists for tests.
func (m *AppManager) Wait() {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}
