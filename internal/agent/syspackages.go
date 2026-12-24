package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const (
	maxJobPackages = 20
	maxJobLines    = 5000
	maxLineLength  = 2000
	jobTimeout     = 30 * time.Minute
)

// packageName is what every package manager accepts in a name, and it cannot
// start with a dash, so a name is never read as an option.
var packageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:@-]{0,100}$`)

// protectedPackages are never removed from the UI: losing them cuts the node
// off or breaks the package manager itself.
var protectedPackages = map[string]bool{
	"openssh-server": true, "openssh-client": true, "openssh": true, "openssh-server-pam": true,
	"network-manager": true, "NetworkManager": true, "networkmanager": true, "systemd": true, "systemd-sysv": true,
	"dhcpcd": true, "dhcpcd5": true, "dhcpcd-base": true, "ifupdown": true, "netplan.io": true, "netplan": true,
	"sudo": true, "sudo-rs": true, "apt": true, "dpkg": true, "dnf": true, "rpm": true, "apk-tools": true,
	"pacman": true, "zypper": true, "libc6": true, "glibc": true, "musl": true, "busybox": true, "bash": true,
	"coreutils": true, "base-files": true, "raspberrypi-sys-mods": true, "raspi-firmware": true, "pi-agent": true,
}

const (
	aptGet         = "apt-get"
	nonInteractive = "--non-interactive"
	noConfirm      = "--noconfirm"
)

// pkgCommand builds the command for an action on a package manager. Nothing
// goes through a shell; names are validated before this is called.
func pkgCommand(mgr, action string, pkgs []string) ([]string, error) {
	type verbs struct{ refresh, install, remove, upgrade []string }
	table := map[string]verbs{
		"apt":    {[]string{aptGet, "update"}, []string{aptGet, "install", "-y", "-o", "Dpkg::Options::=--force-confold"}, []string{aptGet, "remove", "-y"}, []string{aptGet, "upgrade", "-y", "-o", "Dpkg::Options::=--force-confold"}},
		"dnf":    {[]string{"dnf", "-y", "makecache"}, []string{"dnf", "-y", "install"}, []string{"dnf", "-y", "remove"}, []string{"dnf", "-y", "upgrade"}},
		"apk":    {[]string{"apk", "update"}, []string{"apk", "add"}, []string{"apk", "del"}, []string{"apk", "upgrade"}},
		"pacman": {nil, []string{"pacman", "-S", noConfirm, "--needed"}, []string{"pacman", "-R", noConfirm}, []string{"pacman", "-Syu", noConfirm}},
		"zypper": {[]string{"zypper", nonInteractive, "refresh"}, []string{"zypper", nonInteractive, "install"}, []string{"zypper", nonInteractive, "remove"}, []string{"zypper", nonInteractive, "update"}},
	}
	v, ok := table[mgr]
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "package management is not supported for %q", mgr)
	}
	var base []string
	switch action {
	case "refresh":
		base = v.refresh
		if base == nil {
			return nil, status.Error(codes.FailedPrecondition, mgr+" refreshes its lists while upgrading; use upgrade all")
		}
	case "install":
		base = v.install
	case "remove":
		base = v.remove
	case "upgrade_all":
		base = v.upgrade
	}
	if action == "install" || action == "remove" {
		return append(append([]string{}, base...), pkgs...), nil
	}
	return base, nil
}

// checkPackageJob validates a request before anything runs.
func checkPackageJob(action string, pkgs []string) error {
	switch action {
	case "refresh", "upgrade_all":
		if len(pkgs) > 0 {
			return status.Errorf(codes.InvalidArgument, "%s takes no package names", action)
		}
		return nil
	case "install", "remove":
	default:
		return status.Errorf(codes.InvalidArgument, "unknown action %q", action)
	}
	if len(pkgs) == 0 || len(pkgs) > maxJobPackages {
		return status.Errorf(codes.InvalidArgument, "give between 1 and %d package names", maxJobPackages)
	}
	for _, p := range pkgs {
		if !packageName.MatchString(p) {
			return status.Errorf(codes.InvalidArgument, "%q is not a valid package name", p)
		}
		if action == "remove" && protectedPackages[p] {
			return status.Errorf(codes.FailedPrecondition, "%s is kept installed: removing it could cut the node off or break its package manager", p)
		}
	}
	return nil
}

// jobExec runs a command, writes its output to out and returns its exit code.
type jobExec func(ctx context.Context, argv []string, out io.Writer) (int, error)

func realJobExec(ctx context.Context, argv []string, out io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C", "NEEDRESTART_MODE=a")
	cmd.Stdout, cmd.Stderr = out, out
	// Own process group, so a timeout stops the package manager and everything it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

type pkgJob struct {
	id, action string
	pkgs       []string
	state      string
	exit       int
	errText    string
	base       int // absolute number of the first kept line
	lines      []string
	started    time.Time
	finished   time.Time
}

// packageJobs runs one package job at a time and keeps the latest for polling.
type packageJobs struct {
	mu   sync.Mutex
	cur  *pkgJob
	seq  int
	exec jobExec
}

var agentJobs = &packageJobs{exec: realJobExec}

// lineWriter turns a byte stream into capped, numbered lines on a job.
type lineWriter struct {
	jobs *packageJobs
	job  *pkgJob
	pend string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.pend += string(p)
	for {
		i := strings.IndexByte(w.pend, '\n')
		if i < 0 {
			if len(w.pend) > maxLineLength*4 { // a runaway line with no newline
				w.flush(w.pend[:maxLineLength])
				w.pend = ""
			}
			return len(p), nil
		}
		w.flush(strings.TrimRight(w.pend[:i], "\r"))
		w.pend = w.pend[i+1:]
	}
}

func (w *lineWriter) flush(line string) {
	if len(line) > maxLineLength {
		line = line[:maxLineLength] + "…"
	}
	w.jobs.mu.Lock()
	defer w.jobs.mu.Unlock()
	w.job.lines = append(w.job.lines, line)
	if over := len(w.job.lines) - maxJobLines; over > 0 {
		w.job.lines = w.job.lines[over:]
		w.job.base += over
	}
}

func (j *packageJobs) start(e sysEnv, action string, pkgs []string, allowNetboot bool) (string, error) {
	if err := checkPackageJob(action, pkgs); err != nil {
		return "", err
	}
	mgr := detectPackageManager(e.has)
	argv, err := pkgCommand(mgr, action, pkgs)
	if err != nil {
		return "", err
	}
	if netboot, why := detectNetboot(e.fs); netboot && action == "upgrade_all" && !allowNetboot {
		return "", status.Errorf(codes.FailedPrecondition, "this node boots from the network (%s); upgrading everything can replace a kernel the boot server does not know about. Confirm to continue", why)
	}
	j.mu.Lock()
	if j.cur != nil && j.cur.state == "running" {
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, "a package job is already running on this node")
	}
	j.seq++
	job := &pkgJob{id: fmt.Sprintf("%d-%d", time.Now().Unix(), j.seq), action: action, pkgs: pkgs, state: "running", started: time.Now()}
	j.cur = job
	j.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), jobTimeout)
		defer cancel()
		w := &lineWriter{jobs: j, job: job}
		w.flush("$ " + strings.Join(argv, " "))
		code, err := j.exec(ctx, argv, w)
		if w.pend != "" {
			w.flush(w.pend)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		job.exit, job.finished = code, time.Now()
		switch {
		case err != nil:
			job.state, job.errText = "failed", err.Error()
		case ctx.Err() != nil:
			job.state, job.errText = "failed", "stopped after "+jobTimeout.String()
		case code != 0:
			job.state, job.errText = "failed", fmt.Sprintf("exited with code %d", code)
		default:
			job.state = "succeeded"
		}
	}()
	return job.id, nil
}

// clampInt32 converts without wrapping around.
func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

func (j *packageJobs) get(id string, from int) (*pb.PackageJobStatus, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job := j.cur
	if job == nil || (id != "" && job.id != id) {
		return nil, status.Error(codes.NotFound, "no such package job")
	}
	res := &pb.PackageJobStatus{
		JobId: job.id, Action: job.action, Packages: job.pkgs, State: job.state, ExitCode: clampInt32(job.exit), Error: job.errText,
		StartedAt: timestamppb.New(job.started), NextLine: clampInt32(job.base + len(job.lines)),
	}
	if !job.finished.IsZero() {
		res.FinishedAt = timestamppb.New(job.finished)
	}
	if from < job.base {
		from = job.base
	}
	if from-job.base < len(job.lines) {
		res.Lines = append(res.Lines, job.lines[from-job.base:]...)
	}
	return res, nil
}

// StartPackageJob starts one package action in the background.
func (s *AgentService) StartPackageJob(_ context.Context, req *pb.StartPackageJobRequest) (*pb.StartPackageJobResponse, error) {
	id, err := agentJobs.start(realSysEnv(), req.GetAction(), req.GetPackages(), req.GetAllowNetboot())
	if err != nil {
		return nil, err
	}
	return &pb.StartPackageJobResponse{JobId: id}, nil
}

// GetPackageJob reports a job's state and its output from a given line.
func (s *AgentService) GetPackageJob(_ context.Context, req *pb.GetPackageJobRequest) (*pb.PackageJobStatus, error) {
	return agentJobs.get(req.GetJobId(), int(req.GetFromLine()))
}
