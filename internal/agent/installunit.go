package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Installers (the K3s and Docker install scripts) run in a transient systemd unit of their own, not as children of
// the agent. If the agent crashes, is killed for running out of memory or is restarted, the install carries on to its
// end instead of being cut off in the middle of a package. Without systemd (or without systemd-run) they run as
// children of the agent as before.

// installUnitPrefix starts the name of every installer unit, followed by what is being installed.
const installUnitPrefix = "pi-install-"

// installStateDir holds each installer's environment file and log while it runs.
const installStateDir = "/var/lib/pi-agent/installs"

// installUnits runs installers in transient units. The fields are variables so tests can change them.
type installUnits struct {
	dir       string
	available func() bool
}

var defaultInstallUnits = installUnits{dir: installStateDir, available: systemdRunAvailable}

// systemdRunAvailable says whether this node is running systemd and has systemd-run.
func systemdRunAvailable() bool {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return false
	}
	st, err := os.Stat("/run/systemd/system")
	return err == nil && st.IsDir()
}

// scriptDir is where an installer's script is written before it runs. The unit does not share the agent's /tmp (the
// agent's own unit has PrivateTmp=yes, so a script written there is invisible to the installer), so with systemd the
// script goes in the state directory, which both sides see. Without systemd the installer is a child of the agent and
// fallback (the agent's temporary directory) is fine.
func (u installUnits) scriptDir(fallback string) (string, error) {
	if u.available == nil || !u.available() {
		return fallback, nil
	}
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot keep the installer's files safely: %w", err)
	}
	if err := os.Chmod(u.dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot keep the installer's files safely: %w", err)
	}
	return u.dir, nil
}

// errInstallRunning is returned when the same install is already running in its unit.
var errInstallRunning = errors.New("this install is already running on the node")

func installUnitName(what string) string { return installUnitPrefix + what }

// envFileLine writes one KEY=VALUE for a systemd EnvironmentFile. The value is quoted, so spaces and quotes in it
// survive and nothing in it can start another entry.
func envFileLine(kv string) (string, error) {
	key, val, ok := strings.Cut(kv, "=")
	if !ok || key == "" || strings.ContainsAny(key, " \t\"'\\$") {
		return "", fmt.Errorf("%q is not a KEY=VALUE environment entry", key)
	}
	if strings.ContainsAny(val, "\n\r\x00") {
		return "", fmt.Errorf("the value of %s has a line break in it", key)
	}
	val = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(val)
	return key + `="` + val + `"` + "\n", nil
}

// run runs "sh args..." for what ("k3s", "docker") and returns its output. env holds extra KEY=VALUE entries
// (a token among them: it goes to a file only root can read, never onto a command line). When systemd cannot be used
// it is a plain run through r, as the installers always were.
func (u installUnits) run(ctx context.Context, r CommandRunner, what string, env []string, args []string) ([]byte, error) {
	if u.available == nil || !u.available() {
		return r.Run(withStopGrace(ctx, killGraceDefault), env, "sh", args...)
	}
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot keep the installer's files safely: %w", err)
	}
	if err := os.Chmod(u.dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot keep the installer's files safely: %w", err)
	}
	unit := installUnitName(what)
	if installUnitActive(ctx, r, what) { // before touching the files the running one uses
		return nil, fmt.Errorf("%s: %w", what, errInstallRunning)
	}
	envFile, logFile := filepath.Join(u.dir, unit+".env"), filepath.Join(u.dir, unit+".log")

	var b strings.Builder
	for _, kv := range append(childEnv(os.Environ()), env...) {
		line, err := envFileLine(kv)
		if err != nil {
			return nil, err
		}
		b.WriteString(line)
	}
	if err := os.WriteFile(envFile, []byte(b.String()), 0o600); err != nil {
		return nil, fmt.Errorf("cannot write the installer's environment: %w", err)
	}
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		_ = os.Remove(envFile)
		return nil, fmt.Errorf("cannot write the installer's log: %w", err)
	}

	runFor := 3 * time.Hour
	if d, ok := ctx.Deadline(); ok {
		runFor = time.Until(d)
	}
	sdArgs := []string{
		"--unit", unit, "--quiet", "--collect", "--wait", "--description", "pi-controller installer: " + what,
		"--property", "EnvironmentFile=" + envFile,
		"--property", "StandardOutput=append:" + logFile, "--property", "StandardError=append:" + logFile,
		"--property", "RuntimeMaxSec=" + strconv.Itoa(int(runFor.Seconds())+1),
		"--property", "TimeoutStopSec=" + strconv.Itoa(int(killGraceDefault.Seconds())),
		"--", "/bin/sh",
	}
	sdArgs = append(sdArgs, args...)
	out, err := r.Run(ctx, nil, "systemd-run", sdArgs...)

	if ctx.Err() != nil {
		// Out of time: ask the unit to stop (SIGTERM, then after its grace a kill), on a context that still works.
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = r.Run(stopCtx, nil, "systemctl", "stop", unit+".service")
		cancel()
	}
	logged, _ := os.ReadFile(logFile)
	_ = os.Remove(envFile)
	_ = os.Remove(logFile)
	// The install's own output is in the log; what systemd-run said (why it could not start, the exit status) follows.
	return append(logged, out...), err
}

// RunningInstallerUnits lists the installers still running in their units, for example after the agent was restarted
// in the middle of one. Each is a name such as "k3s".
func RunningInstallerUnits(ctx context.Context, r CommandRunner) []string {
	out, err := r.Run(ctx, nil, "systemctl", "list-units", "--no-legend", "--plain", "--state=active,activating,deactivating", installUnitPrefix+"*.service")
	if err != nil {
		return nil
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], installUnitPrefix) || !strings.HasSuffix(f[0], ".service") {
			continue
		}
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(f[0], installUnitPrefix), ".service"))
	}
	return names
}

// installUnitActive says whether what's installer is running in its unit.
func installUnitActive(ctx context.Context, r CommandRunner, what string) bool {
	for _, n := range RunningInstallerUnits(ctx, r) {
		if n == what {
			return true
		}
	}
	return false
}

// AdoptInstallers is called when the agent starts. An installer whose unit is still running is counted as running (so
// the agent waits for it on the way out and refuses to start a second one), and its files are removed once it ends. Files
// of installers that are no longer running are removed now.
func AdoptInstallers(r CommandRunner, log func(string)) {
	adoptInstallers(defaultInstallUnits, r, log, 2*time.Second)
}

func adoptInstallers(u installUnits, r CommandRunner, log func(string), poll time.Duration) {
	running := map[string]bool{}
	if u.available != nil && u.available() {
		for _, n := range RunningInstallerUnits(context.Background(), r) {
			running[n] = true
		}
	}
	entries, _ := os.ReadDir(u.dir)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, installUnitPrefix) {
			continue
		}
		what := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(name, installUnitPrefix), ".env"), ".log")
		if !running[what] {
			_ = os.Remove(filepath.Join(u.dir, name)) // the installer ended while nobody watched: nothing more to wait for
		}
	}
	for what := range running {
		done, err := beginInstaller()
		if err != nil {
			continue
		}
		if log != nil {
			log("The " + what + " installer was still running when the agent started; waiting for it")
		}
		go func(what string) {
			defer done()
			for installUnitActive(context.Background(), r, what) {
				time.Sleep(poll)
			}
			_ = os.Remove(filepath.Join(u.dir, installUnitName(what)+".env"))
			_ = os.Remove(filepath.Join(u.dir, installUnitName(what)+".log"))
		}(what)
	}
}
