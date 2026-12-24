package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	maxJobLines   = 5000
	maxLineLength = 2000
	maxLogBytes   = 8 << 20
	// A package job on an SD card can take hours; it is never hard-killed,
	// because stopping dpkg or rpm halfway breaks packages.
	jobMaxRuntime = 3 * time.Hour
	defaultJobDir = "/var/lib/pi-agent/jobs"
)

// pollEvery is how often a systemd-run job is checked; a variable for tests.
var pollEvery = 2 * time.Second

// Job states.
const (
	jobRunning     = "running"
	jobSucceeded   = "succeeded"
	jobFailed      = "failed"
	jobInterrupted = "interrupted"
)

// pkgJob is one package job. Its metadata is a JSON file next to its log, so
// an agent restart can pick it up again.
type pkgJob struct {
	ID       string    `json:"id"`
	Action   string    `json:"action"`
	Pkgs     []string  `json:"packages"`
	Mode     string    `json:"mode"` // systemd or direct
	Unit     string    `json:"unit,omitempty"`
	State    string    `json:"state"`
	Exit     int       `json:"exit"`
	Error    string    `json:"error,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitempty"`
}

// jobExec runs a command in the agent's own process tree (the fallback where
// there is no systemd) and writes its output to out.
type jobExec func(ctx context.Context, argv []string, out io.Writer) (int, error)

// realJobExec runs argv as a child. On a timeout or cancel it sends SIGTERM
// to the group and then keeps waiting: dpkg and rpm must be allowed to finish
// the step they are in.
func realJobExec(ctx context.Context, argv []string, out io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = jobEnv()
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	// A timeout sends SIGTERM and then waits for the job to finish its step; if
	// it did, report how it ended instead of the context error.
	if err != nil && cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// jobEnv is what a package manager runs with. needrestart only lists what to
// restart: it must never restart the agent in the middle of a job.
func jobEnv() []string {
	return append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C", "NEEDRESTART_MODE=l", "NEEDRESTART_SUSPEND=1")
}

type packageJobs struct {
	mu        sync.Mutex
	cur       *pkgJob
	seq       int
	exec      jobExec
	dir       string
	recovered bool
}

var agentJobs = &packageJobs{exec: realJobExec, dir: defaultJobDir}

func (j *packageJobs) logPath(id string) string  { return filepath.Join(j.dir, id+".log") }
func (j *packageJobs) metaPath(id string) string { return filepath.Join(j.dir, id+".json") }
func (j *packageJobs) exitPath(id string) string { return filepath.Join(j.dir, id+".exit") }

func (j *packageJobs) save(job *pkgJob) {
	b, err := json.Marshal(job)
	if err != nil {
		return
	}
	tmp := j.metaPath(job.ID) + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, j.metaPath(job.ID))
	}
}

// recover loads the newest job from disk once. A job that was running when the
// agent stopped is followed again if systemd still has it, and otherwise
// marked interrupted.
func (j *packageJobs) recoverLatest(e sysEnv) {
	j.mu.Lock()
	if j.recovered {
		j.mu.Unlock()
		return
	}
	j.recovered = true
	metas, _ := filepath.Glob(filepath.Join(j.dir, "*.json"))
	var newest *pkgJob
	for _, m := range metas {
		var job pkgJob
		if b, err := os.ReadFile(m); err == nil && json.Unmarshal(b, &job) == nil && (newest == nil || job.Started.After(newest.Started)) {
			jj := job
			newest = &jj
		}
	}
	if j.cur == nil {
		j.cur = newest
	}
	job := j.cur
	j.mu.Unlock()
	if job == nil || job.State != jobRunning {
		return
	}
	if job.Mode == "systemd" && j.unitActive(context.Background(), e, job) {
		go j.monitor(e, job)
		return
	}
	j.finishFromExitFile(job)
}

// finishFromExitFile settles a job that is no longer running: by its exit file
// if the wrapper wrote one, and otherwise as interrupted.
func (j *packageJobs) finishFromExitFile(job *pkgJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if b, err := os.ReadFile(j.exitPath(job.ID)); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			j.settle(job, code, nil)
			return
		}
	}
	job.State, job.Error, job.Finished = jobInterrupted, "the package job was lost, probably because the agent or the node restarted; check the packages before trying again", time.Now()
	j.save(job)
}

// settle records an ended job. j.mu must be held.
func (j *packageJobs) settle(job *pkgJob, code int, runErr error) {
	job.Exit, job.Finished = code, time.Now()
	switch {
	case runErr != nil:
		job.State, job.Error = jobFailed, runErr.Error()
	case code != 0:
		job.State, job.Error = jobFailed, fmt.Sprintf("exited with code %d", code)
		if why := lockReason(j.logTail(job.ID)); why != "" {
			job.Error = why
		}
	default:
		job.State = jobSucceeded
	}
	j.save(job)
}

var lockPhrases = []string{
	"Could not get lock", "Unable to acquire the dpkg frontend lock", "Unable to lock directory", "Unable to lock database",
	"another copy is running", "db.lck", "Another app is currently holding the yum lock", "System management is locked", "waiting for process with pid",
}

// lockReason names the likeliest cause when the output shows a lock problem.
func lockReason(tail string) string {
	for _, p := range lockPhrases {
		if strings.Contains(tail, p) {
			return "another package manager is running on this node (it holds the package lock); wait for it to finish and try again"
		}
	}
	return ""
}

func (j *packageJobs) logTail(id string) string {
	lines, _ := j.readLines(id)
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	return strings.Join(lines, "\n")
}

// readLines returns the log's lines, capped in length and number.
func (j *packageJobs) readLines(id string) ([]string, int) {
	f, err := os.Open(j.logPath(id))
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	var lines []string
	total := 0
	sc := bufio.NewScanner(io.LimitReader(f, maxLogBytes))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		total++
		line := strings.TrimRight(sc.Text(), "\r")
		if len(line) > maxLineLength {
			line = line[:maxLineLength] + "…"
		}
		lines = append(lines, line)
		if len(lines) > maxJobLines {
			lines = lines[1:]
		}
	}
	return lines, total
}

// busy says whether another package manager holds the lock, checked before a
// job starts so the reason is clear instead of an exit code.
func packageManagerBusy(e sysEnv, mgr string) bool {
	switch mgr {
	case "pacman":
		return pathExists(e.fs.path("/var/lib/pacman/db.lck"))
	case "apt":
		return flockBusy(e.fs.path("/var/lib/dpkg/lock-frontend")) || flockBusy(e.fs.path("/var/lib/dpkg/lock"))
	case "zypper":
		return pidFileAlive(e.fs.path("/run/zypp.pid"))
	case "dnf":
		return pidFileAlive(e.fs.path("/var/run/dnf.pid"))
	}
	return false
}

func flockBusy(p string) bool {
	f, err := os.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func pidFileAlive(p string) bool {
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return err == nil && pid > 0 && syscall.Kill(pid, 0) == nil
}

func (j *packageJobs) start(ctx context.Context, e sysEnv, action string, pkgs []string, allowNetboot bool) (string, error) {
	pc := newProtectCtx(e)
	if err := checkPackageJob(action, pkgs, pc); err != nil {
		return "", err
	}
	mgr := detectPackageManager(e.has)
	argv, sim, err := pkgCommand(mgr, action, pkgs)
	if err != nil {
		return "", err
	}
	if pc.netboot && action == "upgrade_all" && !allowNetboot {
		_, why := detectNetboot(e.fs)
		return "", status.Errorf(codes.FailedPrecondition, "this node boots from the network (%s); upgrading everything can replace a kernel the boot server does not know about. Confirm to continue", why)
	}
	if packageManagerBusy(e, mgr) {
		return "", status.Error(codes.FailedPrecondition, "another package manager is running on this node; wait for it to finish and try again")
	}
	j.recoverLatest(e)
	j.mu.Lock()
	if j.cur != nil && j.cur.State == jobRunning {
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, "a package job is already running on this node")
	}
	j.mu.Unlock()
	// What the change would do, before it does it.
	if err := simulate(ctx, e, mgr, sim, pc); err != nil {
		return "", err
	}
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return "", status.Errorf(codes.Internal, "cannot keep job records: %v", err)
	}

	j.mu.Lock()
	if j.cur != nil && j.cur.State == jobRunning { // lost a race with another start
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, "a package job is already running on this node")
	}
	j.seq++
	job := &pkgJob{ID: fmt.Sprintf("%d-%d", time.Now().Unix(), j.seq), Action: action, Pkgs: pkgs, State: jobRunning, Started: time.Now(), Mode: "direct"}
	if e.has("systemd-run") && pathExists(e.fs.path("/run/systemd/system")) {
		job.Mode, job.Unit = "systemd", "pi-pkg-"+job.ID
	}
	j.cur = job
	j.save(job)
	j.mu.Unlock()
	_ = os.WriteFile(j.logPath(job.ID), []byte("$ "+strings.Join(argv, " ")+"\n"), 0o600)

	if job.Mode == "systemd" {
		if err := j.startUnit(ctx, e, job, argv); err != nil {
			j.mu.Lock()
			j.settle(job, -1, err)
			j.mu.Unlock()
			return "", status.Errorf(codes.Internal, "could not start the job: %v", err)
		}
		go j.monitor(e, job)
		return job.ID, nil
	}
	go j.runDirect(job, argv)
	return job.ID, nil
}

// startUnit runs the job as a transient systemd service, so it belongs to
// systemd and not to the agent: restarting the agent does not touch it. A small
// wrapper writes the exit code to a file, because systemd forgets a finished
// unit.
func (j *packageJobs) startUnit(ctx context.Context, e sysEnv, job *pkgJob, argv []string) error {
	log, exit := j.logPath(job.ID), j.exitPath(job.ID)
	args := []string{
		"--unit", job.Unit, "--quiet", "--description", "pi-controller package job",
		"--property", "StandardOutput=append:" + log, "--property", "StandardError=append:" + log,
		"--property", fmt.Sprintf("RuntimeMaxSec=%d", int(jobMaxRuntime.Seconds())), "--property", "TimeoutStopSec=30min",
		"--setenv", "DEBIAN_FRONTEND=noninteractive", "--setenv", "LC_ALL=C", "--setenv", "NEEDRESTART_MODE=l", "--setenv", "NEEDRESTART_SUSPEND=1",
		"--setenv", "PI_JOB_EXIT=" + exit,
		"--", "/bin/sh", "-c", `"$@"; code=$?; echo "$code" > "$PI_JOB_EXIT"; exit "$code"`, "pi-pkg",
	}
	out, err := e.run(ctx, "systemd-run", append(args, argv...)...)
	if err != nil {
		return fmt.Errorf("systemd-run: %w %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (j *packageJobs) unitActive(ctx context.Context, e sysEnv, job *pkgJob) bool {
	out, _ := e.run(ctx, "systemctl", "show", "--property=ActiveState", "--value", "--", job.Unit+".service")
	st := strings.TrimSpace(string(out))
	return st == "active" || st == "activating" || st == "deactivating"
}

// monitor waits for a systemd job to end.
func (j *packageJobs) monitor(e sysEnv, job *pkgJob) {
	for {
		time.Sleep(pollEvery)
		if pathExists(j.exitPath(job.ID)) || !j.unitActive(context.Background(), e, job) {
			time.Sleep(pollEvery / 4) // let the wrapper finish writing the exit code
			j.finishFromExitFile(job)
			return
		}
	}
}

func (j *packageJobs) runDirect(job *pkgJob, argv []string) {
	ctx, cancel := context.WithTimeout(context.Background(), jobMaxRuntime)
	defer cancel()
	f, err := os.OpenFile(j.logPath(job.ID), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		j.mu.Lock()
		j.settle(job, -1, err)
		j.mu.Unlock()
		return
	}
	defer f.Close()
	code, runErr := j.exec(ctx, argv, f)
	j.mu.Lock()
	defer j.mu.Unlock()
	if runErr == nil && ctx.Err() != nil && code != 0 {
		runErr = fmt.Errorf("stopped after %s", jobMaxRuntime)
	}
	j.settle(job, code, runErr)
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

func (j *packageJobs) get(e sysEnv, id string, from int) (*pb.PackageJobStatus, error) {
	j.recoverLatest(e)
	j.mu.Lock()
	job := j.cur
	if job == nil || (id != "" && job.ID != id) {
		j.mu.Unlock()
		return nil, status.Error(codes.NotFound, "no such package job")
	}
	snap := *job
	j.mu.Unlock()
	lines, total := j.readLines(snap.ID)
	base := total - len(lines)
	if from < base {
		from = base
	}
	res := &pb.PackageJobStatus{
		JobId: snap.ID, Action: snap.Action, Packages: snap.Pkgs, State: snap.State, ExitCode: clampInt32(snap.Exit), Error: snap.Error,
		StartedAt: timestamppb.New(snap.Started), NextLine: clampInt32(total),
	}
	if !snap.Finished.IsZero() {
		res.FinishedAt = timestamppb.New(snap.Finished)
	}
	if from-base < len(lines) {
		res.Lines = lines[from-base:]
	}
	return res, nil
}

// StartPackageJob starts one package action in the background.
func (s *AgentService) StartPackageJob(ctx context.Context, req *pb.StartPackageJobRequest) (*pb.StartPackageJobResponse, error) {
	id, err := agentJobs.start(ctx, realSysEnv(), req.GetAction(), req.GetPackages(), req.GetAllowNetboot())
	if err != nil {
		return nil, err
	}
	return &pb.StartPackageJobResponse{JobId: id}, nil
}

// GetPackageJob reports a job's state and its output from a given line.
func (s *AgentService) GetPackageJob(_ context.Context, req *pb.GetPackageJobRequest) (*pb.PackageJobStatus, error) {
	return agentJobs.get(realSysEnv(), req.GetJobId(), int(req.GetFromLine()))
}
