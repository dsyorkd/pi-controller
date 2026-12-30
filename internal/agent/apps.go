package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	appOperationTimeout = 20 * time.Minute
	// portLabel records the app's main port on its container, so status can report it later.
	portLabel = "pi-controller.web-port"
	// bindLabel records the address a monitoring app listens on ("all" for every interface).
	bindLabel = "pi-controller.bind"
	// extraPortLabel records a second port (Gitea's SSH port) for the apps that have one.
	extraPortLabel = "pi-controller.extra-port"
)

// AppManager deploys and removes catalog apps as Docker containers. Deploy and
// remove run in the background so a controller call returns at once.
type AppManager struct {
	logger  logger.Interface
	runner  CommandRunner
	script  func(name string) ([]byte, error)
	dataDir string // root for app data, one directory per app
	timeout time.Duration
	// units runs the Docker install script in a unit of its own, when this node has systemd.
	units installUnits
	// k3sBinary is where K3s would be installed; its presence reserves K3s's ports.
	k3sBinary string

	// dockerMu lets only one deploy install Docker at a time.
	dockerMu sync.Mutex

	mu      sync.Mutex
	busy    map[string]pb.AppPhase
	failure map[string]string
	keptAt  map[string]string // where the last deploy moved an app's earlier data, so a status can say where it is
	done    chan struct{}

	// siteURL and setupPoll let tests point the first-time setup step at a fake site.
	siteURL   func(port int) string
	setupPoll time.Duration
}

// NewAppManager creates a manager that uses the real shell and filesystem.
func NewAppManager(log logger.Interface) *AppManager {
	return &AppManager{
		logger:    log.WithField("component", "apps"),
		runner:    execRunner{},
		script:    installScript,
		dataDir:   "/var/lib/pi-agent/apps",
		timeout:   appOperationTimeout,
		units:     defaultInstallUnits,
		k3sBinary: DefaultK3sPaths().Binary,
		busy:      map[string]pb.AppPhase{},
		failure:   map[string]string{},
		setupPoll: setupPoll,
		keptAt:    map[string]string{},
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
	dataMode, settings, err := splitExistingData(req.Settings)
	if err != nil {
		return err
	}
	memLimit, settings, err := splitMemoryLimit(settings)
	if err != nil {
		return err
	}
	args, env, cmd, web, err := spec.prepare(settings, appDir)
	if err != nil {
		return invalidAppError{err.Error()}
	}
	args = append(args, resourceLimitArgs(memLimit, appMemTotalKB())...)
	// A deploy can install Docker, so it counts as an installer from here on.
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

	// Reserve the app first, then check with the lock released: a hung Docker
	// daemon must not block every other call on the manager.
	if err := m.reserve(spec.name, pb.AppPhase_APP_PHASE_DEPLOYING); err != nil {
		return err
	}
	if there, err := m.exists(spec); err != nil {
		m.release(spec.name)
		return err
	} else if there {
		m.release(spec.name)
		return fmt.Errorf("%s is already deployed; remove it first", spec.name)
	}
	if err := m.checkPort(spec, web); err != nil {
		m.release(spec.name)
		return invalidAppError{err.Error()}
	}
	// Data from an earlier deploy keeps the password it was made with, so a new password would not open it: the
	// caller must say whether to reuse it or start fresh. Nothing is moved before every other check has passed.
	m.mu.Lock()
	delete(m.keptAt, spec.name) // a new deploy starts without the last one's note
	m.mu.Unlock()
	if has, err := hasContent(appDir); err != nil {
		m.release(spec.name)
		return err
	} else if has {
		switch dataMode {
		case dataReuse:
		case dataMoveAside:
			moved, err := moveAside(appDir, time.Now())
			if err != nil {
				m.release(spec.name)
				return err
			}
			m.logger.WithFields(map[string]interface{}{"app": spec.name, "kept_at": moved}).Info("Earlier app data moved aside, not deleted")
			m.mu.Lock()
			m.keptAt[spec.name] = moved
			m.mu.Unlock()
		default:
			m.release(spec.name)
			return existingDataError{app: spec.name, dir: appDir}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failure, spec.name)
	m.done = make(chan struct{})
	started = true
	go m.runDeploy(spec, appDir, args, env, cmd, web, m.done, endInstaller, spec.beforeRun(settings, appDir), spec.finisher(settings))
	return nil
}

// reserve marks the app as busy, or says that an operation is already running.
func (m *AppManager) reserve(name string, phase pb.AppPhase) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[name] != pb.AppPhase_APP_PHASE_UNSPECIFIED {
		return fmt.Errorf("an operation on %s is already in progress", name)
	}
	m.busy[name] = phase
	return nil
}

func (m *AppManager) release(name string) {
	m.mu.Lock()
	delete(m.busy, name)
	m.mu.Unlock()
}

// existsTimeout bounds the "is it deployed" check against a hung Docker daemon.
var existsTimeout = 15 * time.Second

// exists asks Docker whether the app's container is there. Only a clear "no
// such container" answer, or no Docker at all, means it is not; a timeout or
// any other failure is returned, so callers do not go on as if it were absent.
func (m *AppManager) exists(spec *appSpec) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), existsTimeout)
	defer cancel()
	out, err := m.runner.Run(ctx, nil, "docker", "inspect", "-f", "{{.State.Status}}", spec.container)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, exec.ErrNotFound) || strings.Contains(strings.ToLower(string(out)), "no such") {
		return false, nil
	}
	return false, fmt.Errorf("could not check whether %s is deployed: %w", spec.name, err)
}

func (m *AppManager) runDeploy(spec *appSpec, appDir string, args, env, cmd []string, web int, done chan struct{}, endInstaller func(), before func() error, finish func(context.Context, *AppManager, int) error) {
	defer close(done)
	defer endInstaller()
	err := m.deploy(spec, appDir, args, env, cmd, web, before)
	if err == nil && finish != nil {
		ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
		if ferr := finish(ctx, m, web); ferr != nil {
			// The container runs, so the phase stays running; the message says what is left to do.
			err = nil
			m.mu.Lock()
			m.failure[spec.name] = "The app is running but its first-time setup was not finished by Pi Controller: " + ferr.Error() + ". Finish it yourself right away."
			m.mu.Unlock()
		}
		cancel()
	}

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

func (m *AppManager) deploy(spec *appSpec, appDir string, args, env, cmd []string, web int, before func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	defer cancel()

	if err := m.ensureDocker(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	if before != nil {
		if err := before(); err != nil {
			return fmt.Errorf("prepare folders: %w", err)
		}
	}
	if spec.uid != 0 {
		// The container runs as an ordinary user, so it owns its data directory.
		// An earlier deploy that ran as root left files it could not write.
		if err := handOver(filepath.Join(appDir, "data"), spec.uid); err != nil {
			return fmt.Errorf("prepare data directory: %w", err)
		}
	}
	runArgs := []string{
		"run", "-d", "--name", spec.container, "--restart", "unless-stopped",
		"--label", portLabel + "=" + strconv.Itoa(web),
	}
	runArgs = append(runArgs, args...)
	runArgs = append(runArgs, spec.image)
	runArgs = append(runArgs, cmd...)
	if out, err := m.runner.Run(ctx, env, "docker", runArgs...); err != nil {
		// A failed run can leave a created container behind, which would block a
		// retry. But if the name was already taken the container is not ours: leave it.
		// A port that is taken ("bind: address already in use") is a different
		// error: the container was created then, and must go.
		if !strings.Contains(string(out), "is already in use by container") {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), existsTimeout)
			_, _ = m.runner.Run(rmCtx, nil, "docker", "rm", "-f", spec.container)
			rmCancel()
		}
		return fmt.Errorf("docker run failed: %w: %s", err, tail(string(out)))
	}
	return nil
}

// ensureDocker installs Docker with its official convenience script when the
// node does not have it yet.
func (m *AppManager) ensureDocker(ctx context.Context) error {
	m.dockerMu.Lock() // two apps deploying at once must not both run the installer
	defer m.dockerMu.Unlock()
	if _, err := m.runner.Run(ctx, nil, "docker", "--version"); err == nil {
		return nil
	}
	script, err := m.script(dockerInstallScript)
	if err != nil {
		return fmt.Errorf("Docker install script: %w", err)
	}
	dir, err := m.units.scriptDir("")
	if err != nil {
		return fmt.Errorf("write Docker install script: %w", err)
	}
	f, err := os.CreateTemp(dir, "docker-install-*.sh")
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
	// The Docker installer runs package managers: see withStopGrace.
	if out, err := m.units.run(ctx, m.runner, "docker", nil, []string{f.Name()}); err != nil {
		return fmt.Errorf("install Docker: %w: %s", err, tail(string(out)))
	}
	return nil
}

// Remove deletes an app's container in the background, and its data when asked.
func (m *AppManager) Remove(req *pb.RemoveAppRequest) error {
	spec, err := lookupApp(req.App)
	if err != nil {
		return err
	}

	if err := m.reserve(spec.name, pb.AppPhase_APP_PHASE_REMOVING); err != nil {
		return err
	}
	if !req.DeleteData {
		if there, err := m.exists(spec); err != nil {
			m.release(spec.name)
			return err
		} else if !there {
			m.release(spec.name)
			return fmt.Errorf("%s is not deployed", spec.name)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failure, spec.name)
	delete(m.keptAt, spec.name) // once the app is removed, a note about where its old data went no longer belongs to it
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
	if out, err := m.runner.Run(ctx, nil, "docker", "rm", "-f", spec.container); err != nil && !strings.Contains(strings.ToLower(string(out)), "no such container") {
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
	busy, failure, kept := m.busy[spec.name], m.failure[spec.name], m.keptAt[spec.name]
	m.mu.Unlock()
	// After a move aside the old data is only findable by its new name, so a status says where it went. The note is
	// only ever added to the message, after the phase is decided: it is not a failure, and it must not change the phase.
	note := func(msg string) string {
		if kept == "" {
			return msg
		}
		if msg != "" {
			msg += ". "
		}
		return msg + "Earlier data was kept at " + kept
	}

	resp := &pb.GetAppStatusResponse{Message: failure, Image: spec.image}
	if busy != pb.AppPhase_APP_PHASE_UNSPECIFIED {
		resp.Phase = busy
		resp.Message = note(resp.Message)
		return resp, nil
	}
	format := `{{.State.Status}} {{index .Config.Labels "` + portLabel + `"}} {{index .Config.Labels "` + bindLabel + `"}}`
	out, err := m.runner.Run(ctx, nil, "docker", "inspect", "-f", format, spec.container)
	if err != nil {
		resp.Phase = pb.AppPhase_APP_PHASE_NOT_DEPLOYED
		if failure != "" {
			resp.Phase = pb.AppPhase_APP_PHASE_FAILED
			resp.Message = note(resp.Message)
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
	if spec.endpointsExtra != nil {
		resp.Endpoints = spec.endpointsExtra(web, m.extraPort(ctx, spec))
	}
	// An app deployed before the bind setting has no label and listens everywhere.
	if len(fields) > 2 && resp.Phase == pb.AppPhase_APP_PHASE_RUNNING && resp.Message == "" {
		if fields[2] == "all" {
			resp.Message = "Listening on every network interface."
		} else {
			resp.Message = "Listening on " + fields[2] + " only."
		}
	}
	resp.Message = note(resp.Message)
	return resp, nil
}

// extraPort reads the app's second port from its container's label; 0 when it has none or cannot be read.
func (m *AppManager) extraPort(ctx context.Context, spec *appSpec) int {
	o, err := m.runner.Run(ctx, nil, "docker", "inspect", "-f", `{{index .Config.Labels "`+extraPortLabel+`"}}`, spec.container)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(o)))
	return n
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

// handOver creates dir if needed and makes it, and everything in it, belong to
// uid. Without root there is nothing to hand over, and Docker will say so if the
// container then cannot write.
func handOver(dir string, uid int) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, uid, uid)
	})
}
