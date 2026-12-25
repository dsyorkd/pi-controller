package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dsyorkd/pi-controller/internal/agent/cirules"
)

// The runner for build jobs: the Gitea family's act_runner, run as the job user with rootless Podman, on top of the
// guard. It is off until someone turns it on, and it never starts unless the guard's check passes (before every start
// and every few seconds while running). The runner's registration token is a secret: it is read from a file only the job
// user can open, goes into the environment of the one register command, and is never written to a command line, a log
// or a status.

const (
	// ciRunnerImage is act_runner 0.6.1, by the digest of its multi-platform index, so the binary taken from it is the
	// one that was looked at. It is pulled by the job user, which is under the network rules like any job.
	ciRunnerImage   = "docker.io/gitea/act_runner@sha256:b5c35d6bdbb9bb25e531230bfc7cc663cb751406cbec90a2a891b85fea54de86"
	ciRunnerVersion = "0.6.1"
	ciRunnerInImage = "/usr/local/bin/act_runner"
	ciPodmanUnit    = "pi-ci-podman.service"
	ciStateFile     = "runner.json"
	ciDefaultLabel  = "pi-ci:docker://public.ecr.aws/docker/library/debian:bookworm-slim"

	// ciRunnerMaxSize is the most the agent will read of the file the job user copied out of the image: the runner is
	// about 22 MB, and a larger file left there must not exhaust the agent.
	ciRunnerMaxSize = 100 << 20
)

// ciRunnerSums are the sha256 sums of the binary inside the image for each CPU it is built for. The agent checks the
// copy it took out of the image against them and installs from the bytes it checked, so the job user cannot swap it.
// There is no 32-bit build.
var ciRunnerSums = map[string]string{
	"amd64": "5eca69cb2c7b7ca3caf21cc75da7f1cd5928e5eab962b3985edef7f492e1e490",
	"arm64": "7837791842a898332c6394fff72fde6b7274da0113266bd5e028ab34d529d2f3",
}

var (
	ciNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	ciLabelRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}:docker://[A-Za-z0-9][A-Za-z0-9._/:@-]{0,255}$`)
)

// CIRunnerParams is what a person gives when turning build jobs on.
type CIRunnerParams struct {
	GitURL string   // the Git server, http(s)://host[:port]
	Token  string   // registration token from the Git server; a secret
	Name   string   // the runner's name on the Git server
	Labels []string // "name:docker://image"; empty means one default label
}

// CIRunnerStatus is what the node says about build jobs. It never holds the token.
type CIRunnerStatus struct {
	Enabled     bool
	Running     bool
	GitURL      string
	Name        string
	Labels      []string
	Version     string
	NameServers string   // the name servers jobs may ask (port 53 only), fixed when jobs were turned on
	GuardError  string   // why the check fails now; empty when it holds
	Problems    []string // what stops jobs from being turned on here, when they are off
	Warnings    []string // things that work but that a person should know, such as a Git server over plain http
}

// ciInputError marks a refusal that comes from what the person gave, as opposed to what the node is like.
type ciInputError struct{ error }

func (e ciInputError) Unwrap() error { return e.error }

func inputErr(format string, a ...any) error { return ciInputError{fmt.Errorf(format, a...)} }

type ciState struct {
	GitURL  string   `json:"git_url"`
	GitAddr string   `json:"git_addr"`
	GitPort int      `json:"git_port"`
	Name    string   `json:"name"`
	Labels  []string `json:"labels"`
}

type ciRunnerPaths struct {
	binary  string // the installed runner, owned by root
	workdir string // the job user's work and registration files
	config  string // the runner's settings, owned by root so jobs cannot loosen them
	home    string // the job user's home
}

func defaultCIRunnerPaths() ciRunnerPaths {
	return ciRunnerPaths{binary: "/usr/local/lib/pi-ci/act_runner", workdir: "/var/lib/pi-ci", config: "/usr/local/lib/pi-ci/runner.yaml", home: "/home/" + ciUser}
}

// CIRunner turns the build runner on and off and reports on it.
type CIRunner struct {
	g      *CIGuard
	r      CommandRunner
	p      ciRunnerPaths
	arch   string
	sums   map[string]string
	image  string
	srcBin string // where the runner is inside the image
	lookup func(host string) ([]netip.Addr, error)
}

// NewCIRunnerForThisNode returns the runner for this node.
func NewCIRunnerForThisNode() *CIRunner {
	g := NewCIGuardForThisNode()
	return &CIRunner{g: g, r: g.r, p: defaultCIRunnerPaths(), arch: runtime.GOARCH, sums: ciRunnerSums, image: ciRunnerImage, srcBin: ciRunnerInImage, lookup: lookupAddrs}
}

func lookupAddrs(host string) ([]netip.Addr, error) {
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, ip := range ips {
		if a, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, a.Unmap())
		}
	}
	return out, nil
}

func (c *CIRunner) statePath() string { return filepath.Join(c.g.p.dir, ciStateFile) }

func (c *CIRunner) readState() (ciState, bool) {
	var st ciState
	b, err := os.ReadFile(c.statePath())
	if err != nil || json.Unmarshal(b, &st) != nil {
		return ciState{}, false
	}
	return st, true
}

// gitTarget reads the Git server's address. The rules need one IPv4 address and a port, so a name must give exactly one
// IPv4 address, and an address that is this node itself, loopback, unspecified, multicast or link-local is refused.
func (c *CIRunner) gitTarget(raw string) (addr string, port int, err error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", 0, inputErr("the Git server address must look like http://192.168.1.20:3000 or https://git.example.lan")
	}
	port = 80
	if u.Scheme == "https" {
		port = 443
	}
	if ps := u.Port(); ps != "" {
		if port, err = strconv.Atoi(ps); err != nil || port < 1 || port > 65535 {
			return "", 0, inputErr("the Git server port %q is not a port", ps)
		}
	}
	var ips []netip.Addr
	if a, perr := netip.ParseAddr(u.Hostname()); perr == nil {
		ips = []netip.Addr{a}
	} else if ips, err = c.lookup(u.Hostname()); err != nil {
		return "", 0, inputErr("cannot look up the Git server %s: %v", u.Hostname(), err)
	}
	var v4 []netip.Addr
	for _, a := range ips {
		if a.Is4() {
			v4 = append(v4, a)
		}
	}
	if len(v4) != 1 {
		return "", 0, inputErr("the Git server %s must have exactly one IPv4 address, it has %d: use that address in the URL", u.Hostname(), len(v4))
	}
	if why := cirules.UnusableNameServer(v4[0]); why != "" {
		return "", 0, inputErr("the Git server address %s is %s: jobs could not reach it", v4[0], why)
	}
	return v4[0].String(), port, nil
}

func (c *CIRunner) validate(p CIRunnerParams) (CIRunnerParams, string, int, error) {
	if len(p.Token) < 8 || strings.ContainsAny(p.Token, " \t\r\n\"'\\$`") {
		return p, "", 0, inputErr("the registration token is missing or has characters a token never has: copy it again from the Git server's runner page")
	}
	if p.Name == "" {
		p.Name = "pi-ci"
	}
	if !ciNameRe.MatchString(p.Name) {
		return p, "", 0, inputErr("the runner's name may hold letters, digits, dots, dashes and underscores, up to 63 characters")
	}
	if len(p.Labels) == 0 {
		p.Labels = []string{ciDefaultLabel}
	}
	if len(p.Labels) > 8 {
		return p, "", 0, inputErr("at most 8 labels")
	}
	for _, l := range p.Labels {
		if !ciLabelRe.MatchString(l) {
			return p, "", 0, inputErr("label %q must look like name:docker://image", l)
		}
	}
	if c.sums[c.arch] == "" {
		return p, "", 0, fmt.Errorf("there is no build runner for this kind of CPU (%s): only 64-bit Intel/AMD and 64-bit ARM nodes can run build jobs", c.arch)
	}
	addr, port, err := c.gitTarget(p.GitURL)
	return p, addr, port, err
}

// Status reports the runner. A node that has it off lists what is missing for turning it on.
func (c *CIRunner) Status(ctx context.Context) CIRunnerStatus {
	st, on := c.readState()
	if !on {
		return CIRunnerStatus{Problems: append(c.g.Preflight(ctx), c.archProblems()...)}
	}
	out := CIRunnerStatus{Enabled: true, GitURL: st.GitURL, Name: st.Name, Labels: st.Labels, Version: ciRunnerVersion}
	if b, err := os.ReadFile(filepath.Join(c.g.p.dir, ciServersFile)); err == nil {
		out.NameServers = strings.TrimSpace(string(b))
	}
	if strings.HasPrefix(st.GitURL, "http://") {
		out.Warnings = append(out.Warnings, "The Git server is reached over plain http: the registration token, and what the runner sends the Git server later, cross your network unencrypted. Put the Git server behind https, then turn build jobs off and on again with its https address.")
	}
	if err := c.g.Check(ctx); err != nil {
		out.GuardError = err.Error()
	}
	if s, _ := c.g.out(ctx, "systemctl", "is-active", ciRunnerUnit); s == "active" {
		out.Running = true
	}
	return out
}

func (c *CIRunner) archProblems() []string {
	if c.sums[c.arch] == "" {
		return []string{"there is no build runner for this kind of CPU (" + c.arch + "): only 64-bit Intel/AMD and 64-bit ARM nodes can run build jobs"}
	}
	return nil
}

// Enable turns build jobs on: the guard, the runner binary, its settings, its registration and its units. Anything that
// fails after the guard is on takes the whole thing off again, so a half-made runner is never left behind.
func (c *CIRunner) Enable(ctx context.Context, in CIRunnerParams) (err error) {
	p, addr, port, err := c.validate(in)
	if err != nil {
		return err
	}
	if _, on := c.readState(); on {
		return errors.New("build jobs are already on: turn them off first to change the Git server or the token")
	}
	if err := c.g.Enable(ctx, CIParams{GitAddr: addr, GitPort: port}); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if derr := c.Disable(ctx); derr != nil {
				err = errors.Join(err, fmt.Errorf("and taking it off again failed: %w", derr))
			}
		}
	}()
	uid, err := c.g.ensureUser(ctx)
	if err != nil {
		return err
	}
	if err = c.installBinary(ctx, uid); err != nil {
		return err
	}
	if err = c.writeConfig(p); err != nil {
		return err
	}
	if err = c.register(ctx, uid, p); err != nil {
		return err
	}
	st, _ := json.Marshal(ciState{GitURL: p.GitURL, GitAddr: addr, GitPort: port, Name: p.Name, Labels: p.Labels})
	if err = atomicWrite(c.statePath(), st, 0o600); err != nil {
		return err
	}
	return c.writeUnits(ctx, uid)
}

// jobEnv is the whole environment the job user's commands get: nothing of the agent's own.
func (c *CIRunner) jobEnv(uid int) []string {
	return []string{"env", "-i", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + c.p.home, "USER=" + ciUser, "XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(uid)}
}

// asJob runs a command as the job user with a clean environment, from the job user's own home: the folder the agent
// was started in may be one the job user cannot enter (a real CI run showed exactly that).
func (c *CIRunner) asJob(ctx context.Context, uid int, cmd ...string) (string, error) {
	args := append([]string{"--reuid", ciUser, "--regid", ciUser, "--init-groups"}, c.jobEnv(uid)...)
	args = append(args, "sh", "-c", `cd "$HOME" && exec "$@"`, "sh")
	return c.g.out(ctx, "setpriv", append(args, cmd...)...)
}

// installBinary takes the runner out of its image as the job user, then, as root, checks the copy against the sum of the
// build that was looked at and writes the root-owned binary from the bytes it checked.
func (c *CIRunner) installBinary(ctx context.Context, uid int) error {
	if err := os.MkdirAll(c.p.workdir, 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(c.p.workdir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s must be a plain folder", c.p.workdir)
	}
	if err := os.Lchown(c.p.workdir, uid, uid); err != nil && !os.IsPermission(err) {
		return err
	}
	staged := filepath.Join(c.p.workdir, "act_runner.staged")
	// The job user owns this folder, so whatever is at the path is theirs to plant. Remove it (a link goes, not its
	// target) before the copy, and read what is there afterwards without following links.
	if err := removeIfThere(staged); err != nil {
		return err
	}
	if out, err := c.asJob(ctx, uid, "podman", "pull", "-q", c.image); err != nil {
		return fmt.Errorf("could not pull the runner image: %s", oneLine([]byte(out)))
	}
	id, err := c.asJob(ctx, uid, "podman", "create", c.image)
	if err != nil || id == "" {
		return fmt.Errorf("could not unpack the runner image: %s", oneLine([]byte(id)))
	}
	defer func() { _, _ = c.asJob(ctx, uid, "podman", "rm", "-f", id) }()
	if out, err := c.asJob(ctx, uid, "podman", "cp", id+":"+c.srcBin, staged); err != nil {
		return fmt.Errorf("could not copy the runner out of its image: %s", oneLine([]byte(out)))
	}
	defer func() { _ = os.Remove(staged) }()
	b, err := readPlainFile(staged, ciRunnerMaxSize)
	if err != nil {
		return fmt.Errorf("the copied runner cannot be used: %w", err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != c.sums[c.arch] {
		return fmt.Errorf("the runner taken from its image is not the build this agent knows (sha256 %s, expected %s): not installing it", got, c.sums[c.arch])
	}
	return atomicWrite(c.p.binary, b, 0o755)
}

// removeIfThere removes a file, a link (not its target) or an empty folder, and does not mind that there was none.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot clear %s: %w", path, err)
	}
	return nil
}

// readPlainFile reads a regular file of at most limit bytes without following a link at the path. A pipe, a device, a
// link or a file that is too large is refused: they are what a job could leave where root is about to read.
func readPlainFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file", path)
	}
	if fi.Size() > limit {
		return nil, fmt.Errorf("%s is larger than the %d bytes a runner can be", path, limit)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than the %d bytes a runner can be", path, limit)
	}
	return b, nil
}

// writeSecretFile makes a new file that only its owner can read, never following a link or reusing a file that is
// there: what is at the path is removed first, and the file is made with O_EXCL and O_NOFOLLOW. The owner is changed
// through the open file, not by path, so a link planted in between cannot redirect it.
func writeSecretFile(path string, data []byte, uid int) error {
	if err := removeIfThere(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chown(uid, uid); err != nil && !os.IsPermission(err) {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Close()
}

// configText is the runner's settings. Jobs get no privileges, no capabilities, a read-only root and fixed limits, no
// cache server (it would listen on the node, which jobs may not reach), and one job at a time.
func (c *CIRunner) configText(labels []string) string {
	var b strings.Builder
	b.WriteString("log:\n  level: info\nrunner:\n  file: " + filepath.Join(c.p.workdir, ".runner") + "\n  capacity: 1\n  timeout: 1h\n  insecure: false\n  labels:\n")
	for _, l := range labels {
		b.WriteString("    - " + strconv.Quote(l) + "\n")
	}
	b.WriteString("cache:\n  enabled: false\ncontainer:\n  network: \"\"\n  privileged: false\n")
	b.WriteString("  options: \"--cap-drop ALL --security-opt no-new-privileges --read-only --tmpfs /tmp --memory 2g --pids-limit 512 --cpus 2\"\n")
	// "-" finds the host by itself but mounts no socket into job containers: a job that had the socket could start
	// containers without any of the options above and read the runner's own files. The runner process gets the socket
	// through DOCKER_HOST in its unit instead.
	b.WriteString("  docker_host: \"-\"\n  force_pull: false\n  valid_volumes: []\n")
	b.WriteString("host:\n  workdir_parent: " + filepath.Join(c.p.workdir, "work") + "\n")
	return b.String()
}

func (c *CIRunner) writeConfig(p CIRunnerParams) error {
	return atomicWrite(c.p.config, []byte(c.configText(p.Labels)), 0o644)
}

// register signs the runner in with the registration token. The token goes into a file only the job user can read and
// from there into the environment of the register command alone; the file is removed afterwards, success or not.
func (c *CIRunner) register(ctx context.Context, uid int, p CIRunnerParams) error {
	tokenFile := filepath.Join(c.p.workdir, ".register-token")
	if err := writeSecretFile(tokenFile, []byte(p.Token+"\n"), uid); err != nil {
		return fmt.Errorf("cannot keep the token safely for the one sign-in: %w", err)
	}
	defer func() { _ = os.Remove(tokenFile) }()
	// act_runner has no setting for the token except its command line (which any local user could read) and its
	// prompt, so the one token line is read from the file by the prompt. Every other answer is given as a flag.
	// The runner keeps asking an unreachable server until it is stopped, so the sign-in gets a time limit.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	script := `cd "$1" && exec "$2" register -c "$3" --instance "$4" --name "$5" --labels "$6" < "$7"`
	out, err := c.asJob(ctx, uid, "sh", "-c", script, "sh", c.p.workdir, c.p.binary, c.p.config, p.GitURL, p.Name, strings.Join(p.Labels, ","), tokenFile)
	if err != nil {
		return fmt.Errorf("the Git server did not accept the runner: %s", oneLine(redact([]byte(out), p.Token)))
	}
	return nil
}

func redact(b []byte, secret string) []byte {
	return []byte(strings.ReplaceAll(string(b), secret, "[token]"))
}

// writeUnits installs the Podman socket unit and the runner unit and starts them. The runner unit starts only after
// the rules are loaded and the guard's check passes, and the guard's timer stops it when the check stops passing.
func (c *CIRunner) writeUnits(ctx context.Context, uid int) error {
	u := strconv.Itoa(uid)
	sock := "/run/user/" + u + "/podman/podman.sock"
	units := map[string]string{
		ciPodmanUnit: "[Unit]\nDescription=Pi Controller: Podman socket for build jobs\nRequires=user@" + u + ".service " + ciRulesUnit + "\nAfter=user@" + u + ".service " + ciRulesUnit + "\nPartOf=" + ciRunnerUnit + "\n\n[Service]\nUser=" + ciUser + "\nEnvironment=XDG_RUNTIME_DIR=/run/user/" + u + "\nExecStartPre=/bin/mkdir -p " + filepath.Dir(sock) + "\nExecStart=/usr/bin/podman system service --time=0 unix://" + sock + "\nRestart=on-failure\n",
		ciRunnerUnit: "[Unit]\nDescription=Pi Controller: build job runner\nRequires=" + ciRulesUnit + " " + ciPodmanUnit + "\nAfter=" + ciRulesUnit + " " + ciPodmanUnit + " network-online.target\nWants=network-online.target\n\n[Service]\nUser=" + ciUser + "\nWorkingDirectory=" + c.p.workdir + "\nEnvironment=XDG_RUNTIME_DIR=/run/user/" + u + "\nEnvironment=DOCKER_HOST=unix://" + sock + "\nEnvironment=HOME=" + c.p.home + "\nExecStartPre=+" + c.g.exe + " ci-check\nExecStart=" + c.p.binary + " daemon --once -c " + c.p.config + "\nRestart=always\nRestartSec=5\nPrivateTmp=yes\n\n[Install]\nWantedBy=multi-user.target\n",
	}
	for name, text := range units {
		if err := atomicWrite(filepath.Join(c.g.p.systemd, name), []byte(text), 0o644); err != nil {
			return fmt.Errorf("could not write %s: %w", name, err)
		}
	}
	for _, step := range [][]string{{"daemon-reload"}, {"enable", "--now", ciPodmanUnit}, {"enable", "--now", ciRunnerUnit}} {
		if out, err := c.g.out(ctx, "systemctl", step...); err != nil {
			return fmt.Errorf("systemctl %s failed: %s", strings.Join(step, " "), oneLine([]byte(out)))
		}
	}
	return nil
}

// Disable stops the runner and removes it, its settings, its registration and the guard. The runner stays listed on
// the Git server until someone removes it there. The job user and its home stay: they may hold a person's work.
func (c *CIRunner) Disable(ctx context.Context) error {
	for _, step := range [][]string{{"disable", "--now", ciRunnerUnit}, {"disable", "--now", ciPodmanUnit}} {
		_, _ = c.g.out(ctx, "systemctl", step...)
	}
	var errs []error
	for _, f := range []string{
		filepath.Join(c.g.p.systemd, ciRunnerUnit), filepath.Join(c.g.p.systemd, ciPodmanUnit), c.p.binary, c.p.config,
		filepath.Join(c.p.workdir, ".runner"), filepath.Join(c.p.workdir, ".register-token"), c.statePath(),
	} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	errs = append(errs, c.g.Disable(ctx))
	return errors.Join(errs...)
}
