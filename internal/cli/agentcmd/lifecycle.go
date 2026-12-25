package agentcmd

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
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
	run     func(name string, args ...string) error
	root    string // prefix for installed paths (PI_INSTALL_ROOT), empty on a real machine
	exePath func() (string, error)
	stdout  io.Writer
	hasUnit func() bool
	// download fetches this machine's binary; verified is false when the control plane gave no checksum to compare with.
	download func(api *controllerAPI, dest string) (verified bool, err error)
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

// digestHeader is the response header in which the control plane gives the SHA-256 of the binary it serves.
// It is the same controller's word, so it catches a damaged or partial download, not a controller that was
// taken over.
const digestHeader = "X-Pi-Sha256"

func downloadBinary(api *controllerAPI, dest string) (verified bool, err error) {
	resp, err := api.http.Get(api.base + "/download/" + binaryName())
	if err != nil {
		return false, fmt.Errorf("download the new binary: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download the new binary: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return false, err
	}
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, hash), resp.Body); err != nil {
		f.Close()
		return false, fmt.Errorf("download the new binary: %w", err)
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	// No header at all is an older control plane. A header that is there but empty, repeated or not a SHA-256
	// is a control plane that is broken or tampered with, and is not treated as "no checksum".
	values := resp.Header.Values(digestHeader)
	if len(values) == 0 {
		return false, nil
	}
	want := strings.ToLower(strings.TrimSpace(values[0]))
	if _, err := hex.DecodeString(want); len(values) != 1 || len(want) != sha256.Size*2 || err != nil {
		_ = os.Remove(dest)
		return false, fmt.Errorf("download the new binary: the control plane's %s header is not a SHA-256, so nothing was replaced", digestHeader)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		_ = os.Remove(dest)
		return false, fmt.Errorf("download the new binary: it does not match the checksum the control plane gave (got %s, expected %s); the download is damaged or incomplete, so nothing was replaced", got, want)
	}
	return true, nil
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
		var verified bool
		verified, err = s.download(api, staged)
		if err == nil && !verified {
			s.say("Warning: the control plane gave no checksum (an older version), so this download could not be checked.")
		}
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
			sys := realSystem()
			if err := checkServerFlag(sys, removeServer); err != nil {
				return err
			}
			if nothingInstalled(sys, &f) {
				fmt.Fprintln(cmd.OutOrStdout(), "Nothing to uninstall: no pi service, config or data was found on this machine.")
				return nil
			}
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
			return runUninstall(sys, api, &f, keepData, removeServer)
		},
	}
	f.bind(cmd)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&offline, "offline", false, "do not contact the control plane (it is unreachable or gone)")
	cmd.Flags().BoolVar(&keepData, "keep-data", false, "keep /var/lib/pi (the agent token and control plane link)")
	cmd.Flags().BoolVar(&removeServer, "remove-server", false, "also remove the pi-controller server on this machine, with its database, CA and keys")
	return cmd
}

// checkServerFlag refuses to go on when the pi-controller server is installed
// here and --remove-server was not given.
func checkServerFlag(s *system, removeServer bool) error {
	if _, err := os.Stat(s.path("/etc/systemd/system/" + serverServiceName)); err == nil && !removeServer {
		return fmt.Errorf("this machine also runs the pi-controller server (%s), which shares the node's data directory; "+
			"uninstalling would remove its database, CA and keys. Pass --remove-server if you want the server removed too", serverServiceName)
	}
	return nil
}

// nothingInstalled reports whether no part of pi is left to remove, so that a
// second uninstall says so instead of failing.
func nothingInstalled(s *system, f *lifecycleFlags) bool {
	if s.hasUnit() {
		return false
	}
	paths := []string{"/etc/systemd/system/" + serverServiceName, installedConfig, installedBinary, serverDataDir, agentJobsDir}
	for _, p := range paths {
		if !absent(s.path(p)) {
			return false
		}
	}
	// The agent's own data directory, wherever the config or flags put it.
	if files, err := locateAgentFiles(f.config, f.dataDir); err == nil {
		if !absent(filepath.Join(files.dir, linkFileName)) || !absent(files.tokenFile) || !absent(filepath.Join(files.dir, "raft-tls")) {
			return false
		}
	}
	return true
}

// absent is true only when the path is known not to exist; any other error
// counts as "something may be there".
func absent(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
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
// agentJobsDir is where the agent keeps its package job logs.
const agentJobsDir = "/var/lib/pi-agent/jobs"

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
	"ca/ca.key", "ca/ca.crt", "jwt.secret", "initial-admin-password",
	"tls/ui.key", "tls/ui.crt", "tls/ui.pending.key", "tls/ui.pending.id",
	"agent/agent-tls.key", "agent/agent-tls.crt",
}

// within reports whether path is dir or inside it, on a path boundary.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeServerData deletes the server's data: everything in the default data
// directory, and the known secret, database and backup files wherever the
// config puts them. It never deletes a certificate or key from a TLS directory
// the config points elsewhere (the user may have supplied it): that is listed
// as left. It returns every failure, so nothing is reported as removed that was
// not, and prints what was removed and what was left.
func removeServerData(s *system) error {
	def := s.path(serverDataDir)
	// If the default data directory is a link (data on another disk) its target
	// may be shared with other things, so nothing inside the target is deleted:
	// only the link goes, and the target is listed for the user to clean up.
	var target string
	if fi, err := os.Lstat(def); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		r, err := filepath.EvalSymlinks(def)
		if err != nil {
			return fmt.Errorf("resolve the data folder link %s (nothing was deleted): %w", def, err)
		}
		target = r
	}
	inDefault := func(path string) bool { return within(path, def) }
	// inTarget: a configured path that lies inside the link's target.
	inTarget := func(path string) bool {
		if target == "" || inDefault(path) {
			return false // not configured, or reached through the link itself
		}
		if r, err := filepath.EvalSymlinks(path); err == nil {
			path = r
		}
		return within(path, target)
	}
	var errs []error
	var removed, left []string
	rm := func(path string) {
		err := os.Remove(path)
		switch {
		case err == nil:
			removed = append(removed, path)
		case !os.IsNotExist(err):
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
		if dataDir != "" && inTarget(dataDir) {
			left = append(left, dataDir+" (inside the linked data folder: its database, keys and Raft log were not deleted)")
		} else if dataDir != "" && !inDefault(dataDir) {
			for _, f := range serverSecretFiles {
				rm(filepath.Join(dataDir, f))
			}
			// A CA set aside when this node joined a fleet keeps its key.
			aside, _ := filepath.Glob(filepath.Join(dataDir, "ca.pre-fleet-*"))
			for _, d := range aside {
				rm(filepath.Join(d, "ca.key"))
				rm(filepath.Join(d, "ca.crt"))
				_ = os.Remove(d)
			}
			if m, _ := filepath.Glob(filepath.Join(dataDir, "backups", "pre-fleet-*.db")); len(m) > 0 {
				for _, f := range m {
					rm(f)
				}
			}
			for _, d := range []string{"ca", "tls", "agent", "backups"} {
				_ = os.Remove(filepath.Join(dataDir, d)) // only when emptied above
			}
			// The default identity directory is pi's own.
			for _, name := range fleetIdentityFiles {
				rm(filepath.Join(dataDir, "raft-tls", name))
			}
			_ = os.Remove(filepath.Join(dataDir, "raft-tls"))
			left = append(left, dataDir+" (anything else in it)")
		}
		if t := sp.Fleet.Replication.TLSDir; t != "" && !inDefault(t) && !inTarget(t) {
			left = append(left, t+" (a TLS directory set in the config: certificates and keys there may be yours, so none were deleted)")
		}
		if p := sp.Database.Path; p != "" || dataDir != "" {
			if p == "" {
				p = "pi-controller.db" // the server's default name
			}
			if !filepath.IsAbs(p) && dataDir != "" {
				p = filepath.Join(dataDir, p)
			}
			if filepath.IsAbs(p) && inTarget(p) {
				left = append(left, p+" (the database, inside the linked data folder: delete it yourself)")
			} else if filepath.IsAbs(p) && !inDefault(p) {
				for _, suffix := range []string{"", "-wal", "-shm", ".before-wal"} {
					rm(p + suffix)
				}
				rm(filepath.Join(filepath.Dir(p), "secrets.key"))
			}
		}
		if d := sp.Fleet.Replication.DataDir; d != "" && !inDefault(d) && inTarget(d) {
			left = append(left, d+" (the Raft log, inside the linked data folder: delete it yourself)")
		} else if d != "" && !inDefault(d) {
			left = append(left, d+" (the Raft log, which holds fleet secrets: delete it yourself)")
		} else if d == "" && dataDir != "" && !inDefault(dataDir) && !inTarget(dataDir) {
			left = append(left, filepath.Join(dataDir, "raft")+" (the Raft log, if replication was on: delete it yourself)")
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("read the server config to find its data (nothing was deleted): %w", err)
	}
	if target != "" {
		if len(errs) > 0 {
			// Keep the link so a retry resolves the same target again.
			errs = append(errs, fmt.Errorf("the link %s was kept", def))
		} else if err := os.Remove(def); err != nil {
			errs = append(errs, err)
		} else {
			removed = append(removed, def+" (the link)")
		}
		left = append(left, target+" (the data folder behind the link. It still holds pi's database, keys and Raft log. Nothing in it was deleted because it may be shared: delete pi's files there by hand)")
	}
	if fi, err := os.Lstat(def); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		if err := os.RemoveAll(def); err != nil {
			errs = append(errs, err)
		} else {
			removed = append(removed, def+" (the default data directory)")
		}
	}
	// Say where everything is before any error, so what remains is never hidden.
	for _, p := range removed {
		s.say("Removed %s", p)
	}
	for _, p := range left {
		s.say("Left in place: %s", p)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("could not remove all of the server's data; nothing else was removed, fix this and run again: %w", err)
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
	// Package job logs and records the agent keeps (not the apps' data).
	jobs := s.path(agentJobsDir)
	if err := os.RemoveAll(jobs); err != nil {
		return fmt.Errorf("remove %s: %w", jobs, err)
	}
	_ = os.Remove(filepath.Dir(jobs)) // only if nothing else, such as app data, is in it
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
	if err := checkServerFlag(s, removeServer); err != nil {
		return err
	}
	serverUnit := s.path("/etc/systemd/system/" + serverServiceName)
	_, serverErr := os.Stat(serverUnit)
	hasServer := serverErr == nil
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
