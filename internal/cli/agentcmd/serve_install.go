package agentcmd

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

const (
	serverServiceName = "pi-controller.service"
	installedBinary   = "/usr/local/bin/pi"
	serverDataDir     = "/var/lib/pi"
)

// NewInstallServerCommand builds `pi install-server`, which sets this machine up
// to serve the API and UI as a systemd service. The service runs as root, like
// a normal node agent, because the agent built into it drives GPIO and installs
// K3s and apps.
func NewInstallServerCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "install-server",
		Short: "Run this machine as a node that also serves the API and UI (systemd, as root)",
		Long: `Installs the pi binary, a config and the pi-controller systemd service on this
machine. The service runs as root because the node agent inside it needs to
drive GPIO and install K3s and apps. If this machine already runs the separate
pi-client agent service, that service is stopped and disabled so the two do not
fight over the agent port; the machine keeps its node identity. Run as root.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInstallServer(realSystem())
		},
	}
}

func runInstallServer(s *system) error {
	if s.root == "" && os.Geteuid() != 0 {
		return fmt.Errorf("run as root (sudo pi install-server): the node agent needs root for GPIO, K3s and apps")
	}
	exe, err := s.exePath()
	if err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	dest := s.path(installedBinary)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if exe != dest {
		if err := copyFile(exe, dest+".new"); err != nil {
			return err
		}
		if err := os.Rename(dest+".new", dest); err != nil {
			return fmt.Errorf("install %s: %w", dest, err)
		}
		s.say("Installed %s", dest)
	}

	// The unit's working directory, so it is needed whether or not a config
	// already exists; without it the service crash-loops.
	if err := os.MkdirAll(s.path(serverDataDir), 0o700); err != nil {
		return err
	}
	if err := writeServerConfig(s); err != nil {
		return err
	}
	if s.hasUnit() {
		s.say("Stopping the separate %s: this machine's agent now runs inside %s", serviceName, serverServiceName)
		_ = s.run("systemctl", "disable", "--now", serviceName)
		_ = os.Remove(s.path("/etc/systemd/system/" + serviceName))
	}
	if err := writeServerUnit(s); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", serverServiceName}, {"restart", serverServiceName}} {
		if err := s.run("systemctl", args...); err != nil {
			return err
		}
	}
	if err := staysActive(s); err != nil {
		return err
	}
	s.say("Done. %s is running; this machine serves the UI and is a node.", serverServiceName)
	sayFirstPassword(s)
	return nil
}

// sayFirstPassword tells a newcomer where the first sign-in password is. It
// names the file and never prints the password, which could end up in a
// terminal log or a CI transcript. It says nothing once the file is gone, which
// is what changing the password and deleting the file leaves.
func sayFirstPassword(s *system) {
	pw := filepath.Join(serverDataDir, "initial-admin-password")
	if _, err := os.Stat(s.path(pw)); err != nil {
		return
	}
	s.say("Sign in as admin. The first password is in %s (sudo cat %s). Change it after you sign in, then delete the file.", pw, pw)
}

// serverSettle is how long the service must stay up, checked twice, before the
// install reports success. A crash-looping unit restarts every few seconds, so a
// single early check can catch it between crashes.
var serverSettle = 4 * time.Second

func staysActive(s *system) error {
	for i := 0; i < 2; i++ {
		time.Sleep(serverSettle)
		if err := s.run("systemctl", "is-active", "--quiet", serverServiceName); err != nil {
			return fmt.Errorf("%s did not stay up; see: journalctl -u %s", serverServiceName, serverServiceName)
		}
	}
	return nil
}

// writeServerConfig writes /etc/pi/pi.yaml unless one exists, so a machine that
// was set up by hand keeps its settings.
func writeServerConfig(s *system) error {
	conf := s.path(installedConfig)
	if _, err := os.Stat(conf); err == nil {
		s.say("Keeping the existing %s", conf)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(conf), 0o755); err != nil {
		return err
	}
	body := fmt.Sprintf(`# Written by pi install-server.
serve: true
app:
  data_dir: %q
database:
  path: %q
agent_server:
  auth_token_file: %q
`, serverDataDir, serverDataDir+"/pi-controller.db", serverDataDir+"/agent.token")
	return os.WriteFile(conf, []byte(body), 0o600)
}

func writeServerUnit(s *system) error {
	unit := fmt.Sprintf(`[Unit]
Description=Pi node that also serves the API and UI
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=%s --serve --config %s
WorkingDirectory=%s
Restart=always
RestartSec=5
# When the service stops only the agent is told to exit. An installer it started
# (apt, dpkg, the K3s or Docker installer) is left to finish its step instead of
# being killed in the middle of a package; systemd kills what is left only after
# TimeoutStopSec, the same wait the agent allows an installer.
KillMode=mixed
TimeoutStopSec=1800
# On a small node (a Pi Zero 2 W has 512 MB) the kernel's out-of-memory killer picks
# an app or a build before it picks the agent that manages them. The agent is also
# asked to collect garbage early rather than grow, which costs nothing at its size.
OOMScoreAdjust=-500
Environment=GOMEMLIMIT=256MiB
# Root, because the agent inside drives GPIO and installs K3s and apps. No
# ProtectSystem: installing software writes to /usr and /etc.
NoNewPrivileges=yes
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`, installedBinary, installedConfig, serverDataDir)
	path := s.path("/etc/systemd/system/" + serverServiceName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(unit), 0o644)
}
