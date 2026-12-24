package agentcmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const (
	serviceName      = "pi-client.service"
	defaultUpgradeIn = 15 * time.Minute
)

// system runs commands and replaces files; tests swap it for a fake.
type system struct {
	run      func(name string, args ...string) error
	root     string // prefix for installed paths (PI_INSTALL_ROOT), empty on a real machine
	exePath  func() (string, error)
	stdout   io.Writer
	hasUnit  func() bool
	download func(api *controllerAPI, dest string) error
}

func realSystem() *system {
	s := &system{
		run: func(name string, args ...string) error {
			out, err := exec.Command(name, args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		root:   os.Getenv("PI_INSTALL_ROOT"),
		stdout: os.Stdout,
		exePath: func() (string, error) {
			p, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.EvalSymlinks(p)
		},
		download: downloadBinary,
	}
	s.hasUnit = func() bool {
		_, err := os.Stat(s.path("/etc/systemd/system/" + serviceName))
		return err == nil
	}
	return s
}

func (s *system) path(p string) string { return filepath.Join(s.root, p) }

func (s *system) say(format string, args ...interface{}) { fmt.Fprintf(s.stdout, format+"\n", args...) }

// binaryName is the file the control plane serves for this machine.
func binaryName() string {
	arch := runtime.GOARCH
	if arch == "arm" {
		arch = "armv7"
	}
	return "pi-linux-" + arch
}

func downloadBinary(api *controllerAPI, dest string) error {
	resp, err := api.http.Get(api.base + "/download/" + binaryName())
	if err != nil {
		return fmt.Errorf("download the new binary: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download the new binary: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("download the new binary: %w", err)
	}
	return f.Close()
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

type lifecycleFlags struct {
	config  string
	dataDir string
}

func (f *lifecycleFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.config, "config", "c", "", "config file (default: the installer's /etc/pi/pi.yaml)")
	cmd.Flags().StringVar(&f.dataDir, "data-dir", "", "directory holding agent.token and controller.json (default: from the config)")
}

func (f *lifecycleFlags) api(timeout time.Duration) (*controllerAPI, error) {
	files, err := locateAgentFiles(f.config, f.dataDir)
	if err != nil {
		return nil, err
	}
	return newControllerAPI(files, timeout)
}

// NewMaintenanceCommand builds `maintenance start|end`: upgrade mode by hand,
// for when the agent is stopped or its binary replaced without `pi upgrade`.
func NewMaintenanceCommand() *cobra.Command {
	var f lifecycleFlags
	var dur time.Duration
	root := &cobra.Command{
		Use:   "maintenance",
		Short: "Mark this node as being upgraded so its agent can be stopped safely",
		Long: `While a node is in upgrade mode the control plane does not remove it from the
cluster when its agent goes quiet. Use it when you stop the service or replace
the binary yourself; "pi upgrade" does all of this for you.

Upgrade mode ends on its own after the time you give (default 15m, at most
24h). When it ends, the node gets the usual grace period to come back.`,
	}
	start := &cobra.Command{
		Use:   "start",
		Short: "Enter upgrade mode",
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := f.api(30 * time.Second)
			if err != nil {
				return err
			}
			if err := api.startMaintenance(dur); err != nil {
				return err
			}
			fmt.Printf("Upgrade mode on for %s. Run \"pi maintenance end\" when the agent is back.\n", dur)
			return nil
		},
	}
	start.Flags().DurationVar(&dur, "for", defaultUpgradeIn, "how long upgrade mode lasts")
	end := &cobra.Command{
		Use:   "end",
		Short: "Leave upgrade mode",
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := f.api(30 * time.Second)
			if err != nil {
				return err
			}
			if err := api.endMaintenance(); err != nil {
				return err
			}
			fmt.Println("Upgrade mode ended.")
			return nil
		},
	}
	f.bind(start)
	f.bind(end)
	root.AddCommand(start, end)
	return root
}

// NewUpgradeCommand builds `pi upgrade`.
func NewUpgradeCommand() *cobra.Command {
	var f lifecycleFlags
	var dur time.Duration
	var binary string
	var noRestart bool
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Replace this node's pi binary with a newer one without leaving the cluster",
		Long: `Puts the node in upgrade mode, replaces the binary (downloaded from the control
plane, or --binary FILE), restarts the service and leaves upgrade mode. The
control plane does not remove the node while it is in upgrade mode.

Run it as root. Do not just stop the service and delete the binary: a node whose
agent stays silent past the grace period is taken out of its cluster.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := f.api(5 * time.Minute)
			if err != nil {
				return err
			}
			return runUpgrade(realSystem(), api, dur, binary, noRestart)
		},
	}
	f.bind(cmd)
	cmd.Flags().DurationVar(&dur, "for", defaultUpgradeIn, "how long the control plane waits for the agent to come back")
	cmd.Flags().StringVar(&binary, "binary", "", "install this file instead of downloading from the control plane")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "replace the binary but leave restarting to you (upgrade mode stays on until it times out or you run \"pi maintenance end\")")
	return cmd
}

func runUpgrade(s *system, api *controllerAPI, dur time.Duration, binary string, noRestart bool) error {
	exe, err := s.exePath()
	if err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	s.say("Entering upgrade mode for %s", dur)
	if err := api.startMaintenance(dur); err != nil {
		return err
	}

	staged := exe + ".new"
	defer os.Remove(staged)
	if binary != "" {
		err = copyFile(binary, staged)
	} else {
		s.say("Downloading %s from %s", binaryName(), api.base)
		err = s.download(api, staged)
	}
	if err != nil {
		return fmt.Errorf("%w (still in upgrade mode until it times out; \"pi maintenance end\" ends it)", err)
	}
	if err := s.run(staged, "version"); err != nil {
		return fmt.Errorf("the new binary does not run on this machine: %w", err)
	}
	if err := os.Rename(staged, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	s.say("Replaced %s", exe)

	if noRestart || !s.hasUnit() {
		s.say("Restart the agent yourself, then run \"pi maintenance end\".")
		return nil
	}
	if err := s.run("systemctl", "restart", serviceName); err != nil {
		return fmt.Errorf("restart %s: %w (upgrade mode stays on until it times out)", serviceName, err)
	}
	if err := waitActive(s, 30*time.Second); err != nil {
		return err
	}
	if err := api.endMaintenance(); err != nil {
		return err
	}
	s.say("Upgraded. %s is running the new binary.", serviceName)
	return nil
}

func waitActive(s *system, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		time.Sleep(time.Second)
		if err := s.run("systemctl", "is-active", "--quiet", serviceName); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not stay up; see: journalctl -u %s (upgrade mode stays on until it times out)", serviceName, serviceName)
		}
	}
}

// NewUninstallCommand builds `pi uninstall`.
func NewUninstallCommand() *cobra.Command {
	var f lifecycleFlags
	var yes, offline, keepData, removeServer bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove this node from its cluster and the fleet, then remove pi from this machine",
		Long: `Tells the control plane this node is leaving: it is drained, deleted from
Kubernetes, K3s is removed from it and it disappears from the fleet. Then the
service, binary, config and data on this machine are deleted.

To upgrade pi, use "pi upgrade" instead: uninstalling takes the node out of its
cluster.

With --offline the control plane is not asked. K3s is removed from this machine
and the files are deleted, and the control plane removes the node from the
cluster after the grace period.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes && !confirm(cmd.InOrStdin(), cmd.OutOrStdout()) {
				return fmt.Errorf("cancelled")
			}
			var api *controllerAPI
			if !offline {
				var err error
				if api, err = f.api(6 * time.Minute); err != nil {
					return err
				}
			}
			return runUninstall(realSystem(), api, &f, keepData, removeServer)
		},
	}
	f.bind(cmd)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&offline, "offline", false, "do not contact the control plane (it is unreachable or gone)")
	cmd.Flags().BoolVar(&keepData, "keep-data", false, "keep /var/lib/pi (the agent token and control plane link)")
	cmd.Flags().BoolVar(&removeServer, "remove-server", false, "also remove the pi-controller server on this machine, with its database, CA and keys")
	return cmd
}

func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "This removes the node from its cluster and uninstalls pi from this machine. Continue? [y/N] ")
	line, _ := bufio.NewReader(in).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

// agentOwnFiles are the files pi itself writes into the agent's data directory.
// Uninstall deletes these and nothing else, so a mistaken data directory (a
// token file path such as /etc/agent.token) cannot take a whole directory with it.
var agentOwnFiles = []string{linkFileName, "agent.token", "agent-tls.crt", "agent-tls.key", "ca.pem", "node.pem"}

// fleetIdentityFiles are the fleet identity files (CA certificate, node
// certificate and key) that live in a TLS directory.
var fleetIdentityFiles = []string{"ca.pem", "node.pem", "node.key"}

// removeIdentityDir deletes the fleet identity files in a TLS directory, then
// the directory if it is empty. Files that are not there are not an error.
func removeIdentityDir(dir string) error {
	var errs []error
	for _, name := range fleetIdentityFiles {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	_ = os.Remove(dir)
	return errors.Join(errs...)
}

// serverPaths are the places the server's config says it keeps its data, read
// without loading the config (loading creates directories).
type serverPaths struct {
	App struct {
		DataDir string `yaml:"data_dir"`
	} `yaml:"app"`
	Database struct {
		Path string `yaml:"path"`
	} `yaml:"database"`
	Fleet struct {
		Replication struct {
			DataDir string `yaml:"data_dir"`
			TLSDir  string `yaml:"tls_dir"`
		} `yaml:"replication"`
	} `yaml:"fleet"`
}

// serverSecretFiles are the files the server keeps in its data directory that
// hold keys, passwords or data.
var serverSecretFiles = []string{
	"ca/ca.key", "ca/ca.crt", "jwt.secret", "initial-admin-password", "ui.key", "ui.pending.key",
}

// within reports whether path is dir or inside it, on a path boundary.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeServerData deletes the server's data: everything in the default data
// directory, and the known secret, database and fleet identity files wherever
// the config puts them. It returns every failure, so that nothing is reported as
// removed that was not, and lists configured locations outside the default that
// may hold more.
func removeServerData(s *system) error {
	def := s.path(serverDataDir)
	var errs []error
	var elsewhere []string
	rm := func(path string) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	raw, err := os.ReadFile(s.path(installedConfig))
	switch {
	case err == nil:
		var sp serverPaths
		if err := yaml.Unmarshal(raw, &sp); err != nil {
			return fmt.Errorf("read the server config %s to find its data (nothing was deleted): %w", s.path(installedConfig), err)
		}
		dataDir := sp.App.DataDir
		if dataDir != "" && !within(dataDir, def) {
			for _, f := range serverSecretFiles {
				rm(filepath.Join(dataDir, f))
			}
			if m, _ := filepath.Glob(filepath.Join(dataDir, "backups", "pre-fleet-*.db")); len(m) > 0 {
				for _, f := range m {
					rm(f)
				}
			}
			if err := removeIdentityDir(filepath.Join(dataDir, "raft-tls")); err != nil {
				errs = append(errs, err)
			}
			elsewhere = append(elsewhere, dataDir)
		}
		if t := sp.Fleet.Replication.TLSDir; t != "" && !within(t, def) {
			if err := removeIdentityDir(t); err != nil {
				errs = append(errs, err)
			}
		}
		if p := sp.Database.Path; p != "" {
			if !filepath.IsAbs(p) && dataDir != "" {
				p = filepath.Join(dataDir, p)
			}
			if filepath.IsAbs(p) && !within(p, def) {
				for _, suffix := range []string{"", "-wal", "-shm"} {
					rm(p + suffix)
				}
				rm(filepath.Join(filepath.Dir(p), "secrets.key"))
				elsewhere = append(elsewhere, filepath.Dir(p))
			}
		}
		if d := sp.Fleet.Replication.DataDir; d != "" && !within(d, def) {
			elsewhere = append(elsewhere, d) // the Raft log: listed, not deleted
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("read the server config to find its data (nothing was deleted): %w", err)
	}
	if err := removeIdentityDir(filepath.Join(def, "raft-tls")); err != nil {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(def); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("could not remove all of the server's data; nothing else was removed, fix this and run again: %w", err)
	}
	for _, p := range elsewhere {
		s.say("The server config also keeps data in %s: its known secret and database files were deleted; check that nothing else you need removed is left there.", p)
	}
	return nil
}

// removeAgentData deletes the agent's own files from dir, then the directory
// itself if nothing else is left in it.
func removeAgentData(s *system, dir, tokenFile string) error {
	// The fleet identity of a node lives in a raft-tls directory next to its data.
	if err := removeIdentityDir(filepath.Join(dir, "raft-tls")); err != nil {
		return err
	}
	for _, name := range append([]string{filepath.Base(tokenFile)}, agentOwnFiles...) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", filepath.Join(dir, name), err)
		}
	}
	if err := os.Remove(dir); err != nil {
		// Not empty (or not removable): other files live here, and are left alone.
		s.say("Left %s in place because it holds files pi did not create.", dir)
	}
	return nil
}

func runUninstall(s *system, api *controllerAPI, f *lifecycleFlags, keepData, removeServer bool) error {
	files, err := locateAgentFiles(f.config, f.dataDir)
	if err != nil {
		return err
	}
	serverUnit := s.path("/etc/systemd/system/" + serverServiceName)
	_, serverErr := os.Stat(serverUnit)
	hasServer := serverErr == nil
	if hasServer && !removeServer {
		return fmt.Errorf("this machine also runs the pi-controller server (%s), which shares the node's data directory; "+
			"uninstalling would remove its database, CA and keys. Pass --remove-server if you want the server removed too", serverServiceName)
	}
	if api != nil {
		s.say("Asking the control plane to remove this node (this can take a few minutes)")
		if err := api.uninstall(); err != nil {
			return fmt.Errorf("%w; use --offline if the control plane cannot be reached", err)
		}
	} else {
		removeLocalK3s(s)
		s.say("Offline: the control plane removes this node from its cluster once it has been silent past the grace period.")
	}

	if hasServer {
		_ = s.run("systemctl", "disable", "--now", serverServiceName)
		// The unit file stays until the server's data is gone, so a failed removal
		// can be retried with the same command.
		if !keepData {
			if err := removeServerData(s); err != nil {
				return err
			}
		}
		_ = os.Remove(serverUnit)
		_ = s.run("systemctl", "daemon-reload")
	}
	if s.hasUnit() {
		_ = s.run("systemctl", "disable", "--now", serviceName)
		_ = os.Remove(s.path("/etc/systemd/system/" + serviceName))
		_ = s.run("systemctl", "daemon-reload")
	}
	if !keepData {
		if err := removeAgentData(s, files.dir, files.tokenFile); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(filepath.Dir(s.path(installedConfig)))
	if exe, err := s.exePath(); err == nil {
		if err := os.Remove(exe); err != nil {
			return fmt.Errorf("remove %s: %w", exe, err)
		}
	}
	s.say("Uninstalled.")
	return nil
}

// removeLocalK3s runs K3s's own uninstall script when one is installed.
func removeLocalK3s(s *system) {
	for _, p := range []string{"/usr/local/bin/k3s-uninstall.sh", "/usr/local/bin/k3s-agent-uninstall.sh"} {
		if _, err := os.Stat(s.path(p)); err == nil {
			s.say("Removing K3s with %s", p)
			if err := s.run("sh", s.path(p)); err != nil {
				s.say("K3s removal failed: %v", err)
			}
		}
	}
}
