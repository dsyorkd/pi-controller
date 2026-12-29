package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	tailBytes     = 1 << 20 // how much of a log is read back for display
	keepJobs      = 10
	// A package job on an SD card can take hours; it is never hard-killed,
	// because stopping dpkg or rpm halfway breaks packages.
	jobMaxRuntime = 3 * time.Hour
	// killGrace is how long a job that ignores SIGTERM is left alone after its
	// time limit before SIGKILL. Systemd's TimeoutStopSec uses the same wait.
	killGraceDefault = 30 * time.Minute
	defaultJobDir    = "/var/lib/pi-agent/jobs"
)

// maxLogWrite is how much of a job's output is kept in its log. Past it the
// output is dropped, but the package manager keeps running.
var maxLogWrite = int64(64 << 20)

// pollEvery is how often a systemd-run job is checked; a variable for tests.
var pollEveryNs atomic.Int64

func init() { pollEveryNs.Store(int64(2 * time.Second)) }

func pollEvery() time.Duration { return time.Duration(pollEveryNs.Load()) }

var killGrace = killGraceDefault

// trustedUID owns the jobs folder; a variable for tests, which are not root.
var trustedUID = uint32(0)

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
// the step they are in. Only a job that ignores SIGTERM for killGrace is killed.
func realJobExec(ctx context.Context, argv []string, out io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = jobEnv()
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var killer *time.Timer
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		// A job that ignores SIGTERM is killed only after a long wait.
		killer = time.AfterFunc(killGrace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		return syscall.Kill(-pid, syscall.SIGTERM)
	}
	err := cmd.Run()
	if killer != nil {
		killer.Stop()
	}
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
func (j *packageJobs) planPath(id string) string { return filepath.Join(j.dir, id+".plan") }
func (j *packageJobs) snapPath(id string) string { return filepath.Join(j.dir, id+".before") }
func (j *packageJobs) scriptPath(id string) string {
	return filepath.Join(j.dir, id+".sh")
}

func (j *packageJobs) save(job *pkgJob) {
	b, err := json.Marshal(job)
	if err != nil {
		return
	}
	tmp := j.metaPath(job.ID) + ".tmp"
	if writeNew(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, j.metaPath(job.ID))
	}
}

// writeNew creates a file that must not exist and is not followed through a
// symlink; a leftover is removed first (Remove never follows links).
func writeNew(p string, data []byte, perm os.FileMode) error {
	_ = os.Remove(p)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ensureJobDir makes sure the jobs folder is a real folder that only the
// agent's user can write to. MkdirAll alone would accept an existing folder
// with loose permissions or a symlink, and the job files follow what is there.
func ensureJobDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a plain folder (a symlink or a file)", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s can be written by other users (mode %o)", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != trustedUID {
		return fmt.Errorf("%s is not owned by the agent's user", dir)
	}
	return nil
}

// prune keeps the newest keepJobs jobs and removes the files of the rest.
func (j *packageJobs) prune(keep int) {
	type rec struct {
		id      string
		started time.Time
	}
	var all []rec
	metas, _ := filepath.Glob(filepath.Join(j.dir, "*.json"))
	for _, m := range metas {
		var job pkgJob
		if b, err := os.ReadFile(m); err == nil && json.Unmarshal(b, &job) == nil && job.ID != "" {
			all = append(all, rec{job.ID, job.Started})
		}
	}
	sort.Slice(all, func(a, b int) bool { return all[a].started.After(all[b].started) })
	for i := keep; i < len(all); i++ {
		if j.cur != nil && j.cur.ID == all[i].id && j.cur.State == jobRunning {
			continue
		}
		for _, f := range []string{j.logPath(all[i].id), j.metaPath(all[i].id), j.exitPath(all[i].id), j.planPath(all[i].id), j.scriptPath(all[i].id)} {
			_ = os.Remove(f)
		}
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
	if ensureJobDir(j.dir) != nil {
		j.mu.Unlock()
		return
	}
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
	j.finishFromExitFile(e, job)
}

// finishFromExitFile settles a job that is no longer running: by its exit file
// if the wrapper wrote one, and otherwise as interrupted.
func (j *packageJobs) finishFromExitFile(e sysEnv, job *pkgJob) {
	if b, err := os.ReadFile(j.exitPath(job.ID)); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			var runErr error
			if code == 0 {
				runErr = j.othersMoved(e, job)
			}
			j.mu.Lock()
			defer j.mu.Unlock()
			j.settle(job, code, runErr)
			return
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	job.State, job.Error, job.Finished = jobInterrupted, "the package job was lost, probably because the agent or the node restarted; check the packages before trying again", time.Now()
	j.save(job)
}

// saveSnapshot keeps the installed versions from before a downgrade job starts, for the check afterwards.
func (j *packageJobs) saveSnapshot(ctx context.Context, e sysEnv, mgr string, job *pkgJob) error {
	before, ok := allInstalled(ctx, e, mgr)
	if !ok {
		return errors.New("the installed packages could not be listed, so a change could not be checked afterwards")
	}
	b, err := json.Marshal(before)
	if err != nil {
		return err
	}
	return writeNew(j.snapPath(job.ID), b, 0o600)
}

// othersMoved is the last check of a downgrade: any package besides the ones asked for whose version is not what it
// was before the job ran. It returns an error that says which, or nil.
func (j *packageJobs) othersMoved(e sysEnv, job *pkgJob) error {
	if job.Action != "downgrade" {
		return nil
	}
	var before map[string]string
	if b, err := os.ReadFile(j.snapPath(job.ID)); err != nil || json.Unmarshal(b, &before) != nil {
		return errors.New("the installed versions from before the job were not kept, so whether anything else changed could not be checked")
	}
	after, ok := allInstalled(context.Background(), e, detectPackageManager(e.has))
	if !ok {
		return errors.New("the installed packages could not be listed after the job, so whether anything else changed could not be checked")
	}
	if moved := movedBesides(before, after, job.Pkgs); len(moved) > 0 {
		return fmt.Errorf("the job ended, but these packages that were not asked for have changed too: %s", strings.Join(moved, ", "))
	}
	return nil
}

// settle records an ended job. j.mu must be held.
func (j *packageJobs) settle(job *pkgJob, code int, runErr error) {
	job.Exit, job.Finished = code, time.Now()
	switch {
	case runErr != nil:
		job.State, job.Error = jobFailed, runErr.Error()
	case code != 0:
		job.State, job.Error = jobFailed, fmt.Sprintf("exited with code %d", code)
		tail := j.logTail(job.ID)
		if why := lockReason(tail); why != "" {
			job.Error = why
		} else if why := changedReason(tail); why != "" {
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

const busyMessage = "another package manager is running on this node; wait for it to finish and try again"

const missingToolLine = "pi-controller: awk and sort are needed to check the plan, and one of them is missing, so nothing was run"

const planChangedLine = "pi-controller: the plan changed since it was checked, so nothing was run"

// changedReason explains the two ways a job stops before changing anything
// because the package lists moved under it.
func changedReason(tail string) string {
	switch {
	case strings.Contains(tail, planChangedLine):
		return "the packages available changed after the change was checked, so nothing was run; try again"
	case strings.Contains(tail, "remove is disabled"), strings.Contains(tail, "Packages need to be removed"):
		return "this change needs to remove other packages, which is not allowed from here; nothing was changed"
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

// readLines returns the newest lines of the log, capped in length and number,
// and the total number of lines in the file. Only the last tailBytes are read
// into memory; the total is counted in chunks.
func (j *packageJobs) readLines(id string) ([]string, int) {
	f, err := os.OpenFile(j.logPath(id), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0
	}
	size := fi.Size()
	// Count newlines over the whole file without keeping it.
	total := 0
	buf := make([]byte, 64*1024)
	last := byte('\n')
	for off := int64(0); off < size; {
		n, rerr := f.ReadAt(buf, off)
		if n > 0 {
			total += bytes.Count(buf[:n], []byte{'\n'})
			last = buf[n-1]
			off += int64(n)
		}
		if rerr != nil {
			break
		}
	}
	if last != '\n' {
		total++ // the last line has no newline yet
	}
	start := int64(0)
	if size > tailBytes {
		start = size - tailBytes
	}
	data := make([]byte, size-start)
	n, _ := f.ReadAt(data, start)
	data = data[:n]
	if start > 0 { // drop the partial first line
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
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

// changeInFlight is a variable so the job tests do not depend on the real journal folder.
var changeInFlight = func() string { return agentChanges.inFlight() }

func (j *packageJobs) start(ctx context.Context, e sysEnv, action string, pkgs []string, allowNetboot bool) (string, error) {
	return j.startFrom(ctx, e, action, pkgs, allowNetboot, "")
}

// jobCommand is the command and its dry run for an action. For "downgrade" the names are turned into what the
// package manager is given (saved package files, or name and old version) from the restore point ref.
func jobCommand(ctx context.Context, e sysEnv, mgr, action string, pkgs []string, ref string) (argv, sim []string, err error) {
	if action == "downgrade" {
		if pkgs, err = restoreTokens(ctx, e, mgr, ref, pkgs); err != nil {
			return nil, nil, err
		}
	}
	return pkgCommand(mgr, action, pkgs)
}

// startFrom is start, with the restore point a "downgrade" goes back to.
func (j *packageJobs) startFrom(ctx context.Context, e sysEnv, action string, pkgs []string, allowNetboot bool, ref string) (string, error) {
	pc := newProtectCtx(e)
	if err := checkPackageJob(action, pkgs, pc); err != nil {
		return "", err
	}
	mgr := detectPackageManager(e.has)
	argv, sim, err := jobCommand(ctx, e, mgr, action, pkgs, ref)
	if err != nil {
		return "", err
	}
	if pc.netboot && (action == "upgrade_all" || action == "upgrade_only") && !allowNetboot {
		_, why := detectNetboot(e.fs)
		return "", status.Errorf(codes.FailedPrecondition, "this node boots from the network (%s); upgrading can replace a kernel the boot server does not know about. Confirm to continue", why)
	}
	if packageManagerBusy(e, mgr) {
		return "", status.Error(codes.FailedPrecondition, busyMessage)
	}
	j.recoverLatest(e)
	j.mu.Lock()
	if busy := j.runningMessage(); busy != "" {
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, busy)
	}
	j.mu.Unlock()
	if msg := changeInFlight(); msg != "" {
		return "", status.Error(codes.FailedPrecondition, msg+"; wait for it to finish before changing packages")
	}
	if mgr == "dnf" {
		prot := installedProtected(ctx, e, pc)
		argv, sim = withDnfProtection(argv, prot), withDnfProtection(sim, prot)
	}
	// What the change would do, before it does it.
	var only []string
	if action == "downgrade" {
		if only = stillToPutBack(ctx, e, mgr, ref, pkgs); len(only) == 0 {
			return "", status.Error(codes.FailedPrecondition, alreadyBackMessage)
		}
	}
	if action == "upgrade_only" {
		// an upgrade of a package that is not installed would install it, or do nothing: neither is what was planned
		if have, ok := allInstalled(ctx, e, mgr); ok {
			installed := map[string]bool{}
			for k := range have {
				installed[strings.SplitN(k, ":", 2)[0]] = true
			}
			for _, p := range pkgs {
				if !installed[p] {
					return "", status.Errorf(codes.FailedPrecondition, "%s is not installed, so it cannot be upgraded, and nothing was changed", p)
				}
			}
		}
		only = pkgs // nothing but these may change: they are what was planned and saved in the restore point
	}
	plan, err := simulatePlanWith(ctx, e, mgr, sim, pc, only, action == "upgrade_only")
	if err != nil {
		return "", err
	}
	if err := ensureJobDir(j.dir); err != nil {
		return "", status.Errorf(codes.Internal, "cannot keep job records safely: %v", err)
	}

	j.mu.Lock()
	if busy := j.runningMessage(); busy != "" { // lost a race with another start
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, busy)
	}
	j.prune(keepJobs - 1)
	j.seq++
	job := &pkgJob{ID: fmt.Sprintf("%d-%d", time.Now().Unix(), j.seq), Action: action, Pkgs: pkgs, State: jobRunning, Started: time.Now(), Mode: "direct"}
	if e.has("systemd-run") && pathExists(e.fs.path("/run/systemd/system")) {
		job.Mode, job.Unit = "systemd", "pi-pkg-"+job.ID
	}
	if job.Mode == "systemd" && sim != nil && (!e.has("awk") || !e.has("sort")) {
		j.mu.Unlock()
		return "", status.Error(codes.FailedPrecondition, "awk and sort are needed to check the plan before the change runs, and one of them is missing on this node, so nothing was run")
	}
	j.cur = job
	j.save(job)
	j.mu.Unlock()
	if err := writeNew(j.logPath(job.ID), []byte("$ "+strings.Join(argv, " ")+"\n"), 0o600); err != nil {
		j.mu.Lock()
		j.settle(job, -1, err)
		j.mu.Unlock()
		return "", status.Errorf(codes.Internal, "cannot create the job's log: %v", err)
	}

	if action == "downgrade" {
		if err := j.saveSnapshot(ctx, e, mgr, job); err != nil {
			j.mu.Lock()
			j.settle(job, -1, err)
			j.mu.Unlock()
			return "", status.Errorf(codes.Internal, "%v", err)
		}
	}
	if job.Mode == "systemd" {
		if err := j.startUnit(ctx, e, job, mgr, argv, sim, plan); err != nil {
			j.mu.Lock()
			j.settle(job, -1, err)
			j.mu.Unlock()
			return "", status.Errorf(codes.Internal, "could not start the job: %v", err)
		}
		go j.monitor(e, job)
		return job.ID, nil
	}
	// Run as a child of the agent, so stopping the agent waits for it.
	endInstaller, err := beginInstaller()
	if err != nil {
		j.mu.Lock()
		j.settle(job, -1, err)
		j.mu.Unlock()
		return "", status.Error(codes.Unavailable, err.Error())
	}
	go func() {
		defer endInstaller()
		j.runDirect(e, job, mgr, argv, sim, plan)
	}()
	return job.ID, nil
}

// runningMessage says why a new job cannot start while one runs, with when it
// started and whether it has passed its limit. j.mu must be held.
func (j *packageJobs) runningMessage() string {
	if j.cur == nil || j.cur.State != jobRunning {
		return ""
	}
	since := j.cur.Started.Format(time.RFC1123)
	msg := fmt.Sprintf("a package job (%s) has been running since %s", j.cur.Action, since)
	if over := time.Since(j.cur.Started) - jobMaxRuntime; over > 0 {
		msg += fmt.Sprintf("; it passed its %s limit and was asked to stop, but has not ended. It will be killed %s after that if it still ignores the request", jobMaxRuntime, killGrace)
	}
	return msg
}

// jobScript is what a systemd job runs. It checks the plan again just before
// the command, because the package lists can change after the first check, and
// stops without changing anything if the plan is different. It writes the exit
// code to a file, because systemd forgets a finished unit.
func (j *packageJobs) jobScript(job *pkgJob, mgr string, argv, sim []string) string {
	var b strings.Builder
	exit, code := shQuote(j.exitPath(job.ID)), shQuote(j.exitPath(job.ID)+".code")
	b.WriteString("#!/bin/sh\n")
	b.WriteString("finish() { echo \"$1\" > " + exit + "; exit \"$1\"; }\n")
	if sim != nil {
		// The plan check needs awk and sort. Without them nothing runs, and the
		// package manager is never started with a pipe to a tool that is missing.
		b.WriteString("if ! command -v awk >/dev/null 2>&1 || ! command -v sort >/dev/null 2>&1; then echo " + shQuote(missingToolLine) + "; finish 76; fi\n")
		raw, now := shQuote(j.planPath(job.ID)+".raw"), shQuote(j.planPath(job.ID)+".now")
		b.WriteString(shJoin(sim) + " > " + raw + " 2>&1; rc=$?\n")
		if mgr == "dnf" {
			// --assumeno ends with exit 1 after a complete plan.
			b.WriteString("if grep -q -E 'Transaction Summary|Nothing to do' " + raw + "; then rc=0; else rc=1; fi\n")
		}
		b.WriteString("awk " + shQuote(planAwk[mgr]) + " " + raw + " | sort -u > " + now + "\n")
		b.WriteString("if [ \"$rc\" -ne 0 ] || [ \"$(cat " + shQuote(j.planPath(job.ID)) + ")\" != \"$(cat " + now + ")\" ]; then echo " + shQuote(planChangedLine) + "; finish 75; fi\n")
	}
	// The package manager's output goes through a loop in this shell that stops
	// writing to the log past maxLogWrite but keeps reading. The loop is the
	// shell itself, not another program that could be missing or die, so the
	// manager's pipe is never closed under it.
	b.WriteString("{ " + shJoin(argv) + "; echo \"$?\" > " + code + "; } 2>&1 | { n=0; cut=0; while IFS= read -r line || [ -n \"$line\" ]; do n=$((n + ${#line} + 1)); " +
		"if [ \"$n\" -le " + strconv.FormatInt(maxLogWrite, 10) + " ]; then printf '%s\\n' \"$line\"; elif [ \"$cut\" = 0 ]; then cut=1; printf '%s\\n' " +
		shQuote("[output cut here: the log is limited; the job is still running]") + "; fi; done; }\n")
	// An empty or missing exit code counts as a failure.
	b.WriteString("c=1; [ -s " + code + " ] && read -r c < " + code + "\n")
	b.WriteString("case \"$c\" in ''|*[!0-9]*) c=1;; esac\n")
	b.WriteString("finish \"$c\"\n")
	return b.String()
}

// startUnit runs the job as a transient systemd service, so it belongs to
// systemd and not to the agent: restarting the agent does not touch it.
func (j *packageJobs) startUnit(ctx context.Context, e sysEnv, job *pkgJob, mgr string, argv, sim []string, plan string) error {
	log := j.logPath(job.ID)
	if err := writeNew(j.planPath(job.ID), []byte(plan), 0o600); err != nil {
		return err
	}
	if err := writeNew(j.scriptPath(job.ID), []byte(j.jobScript(job, mgr, argv, sim)), 0o700); err != nil {
		return err
	}
	args := []string{
		"--unit", job.Unit, "--quiet", "--description", "pi-controller package job",
		"--property", "StandardOutput=append:" + log, "--property", "StandardError=append:" + log,
		"--property", fmt.Sprintf("RuntimeMaxSec=%d", int(jobMaxRuntime.Seconds())), "--property", fmt.Sprintf("TimeoutStopSec=%d", int(killGraceDefault.Seconds())),
		"--setenv", "DEBIAN_FRONTEND=noninteractive", "--setenv", "LC_ALL=C", "--setenv", "NEEDRESTART_MODE=l", "--setenv", "NEEDRESTART_SUSPEND=1",
		"--", "/bin/sh", j.scriptPath(job.ID),
	}
	out, err := e.run(ctx, "systemd-run", args...)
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
		time.Sleep(pollEvery())
		if pathExists(j.exitPath(job.ID)) || !j.unitActive(context.Background(), e, job) {
			time.Sleep(pollEvery() / 4) // let the wrapper finish writing the exit code
			j.finishFromExitFile(e, job)
			return
		}
	}
}

func (j *packageJobs) runDirect(e sysEnv, job *pkgJob, mgr string, argv, sim []string, plan string) {
	ctx, cancel := context.WithTimeout(context.Background(), jobMaxRuntime)
	defer cancel()
	f, err := os.OpenFile(j.logPath(job.ID), os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		j.mu.Lock()
		j.settle(job, -1, err)
		j.mu.Unlock()
		return
	}
	defer f.Close()
	if sim != nil { // the same check the systemd script makes
		out, serr := e.run(ctx, sim[0], sim[1:]...)
		if _, ok := parseRemovals(mgr, out, serr); !ok || planNames(mgr, string(out)) != plan {
			_, _ = f.WriteString(planChangedLine + "\n")
			j.mu.Lock()
			j.settle(job, 75, nil)
			j.mu.Unlock()
			return
		}
	}
	code, runErr := j.exec(ctx, argv, &cappedWriter{w: f, left: maxLogWrite})
	if runErr == nil && ctx.Err() != nil && code != 0 {
		runErr = fmt.Errorf("stopped after %s", jobMaxRuntime)
	}
	if runErr == nil && code == 0 {
		runErr = j.othersMoved(e, job)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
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
	id, err := agentJobs.startFrom(ctx, realSysEnv(), req.GetAction(), req.GetPackages(), req.GetAllowNetboot(), req.GetRestoreRef())
	if err != nil {
		return nil, err
	}
	return &pb.StartPackageJobResponse{JobId: id}, nil
}

// GetPackageJob reports a job's state and its output from a given line.
func (s *AgentService) GetPackageJob(_ context.Context, req *pb.GetPackageJobRequest) (*pb.PackageJobStatus, error) {
	return agentJobs.get(realSysEnv(), req.GetJobId(), int(req.GetFromLine()))
}

// cappedWriter passes on up to left bytes and drops the rest, always reporting
// success so that the process writing to it is never stopped by it.
type cappedWriter struct {
	mu   sync.Mutex
	w    io.Writer
	left int64
	cut  bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if int64(len(p)) <= c.left {
		c.left -= int64(len(p))
		_, _ = c.w.Write(p)
		return len(p), nil
	}
	if !c.cut {
		c.cut = true
		_, _ = c.w.Write(p[:c.left])
		_, _ = fmt.Fprintf(c.w, "\n[output cut here: the log is limited; the job is still running]\n")
		c.left = 0
	}
	return len(p), nil
}

const maxPreviewLines = 200

// preview runs the package manager's own dry run of a request and reports
// everything it would remove, marking what is protected. It changes nothing.
func (j *packageJobs) preview(ctx context.Context, e sysEnv, action string, pkgs []string) (*pb.PackagePreview, error) {
	return j.previewFrom(ctx, e, action, pkgs, "")
}

// previewFrom is preview, with the restore point a "downgrade" goes back to.
func (j *packageJobs) previewFrom(ctx context.Context, e sysEnv, action string, pkgs []string, ref string) (*pb.PackagePreview, error) {
	pc := newProtectCtx(e)
	if err := checkPackageJob(action, pkgs, pc); err != nil {
		return nil, err
	}
	mgr := detectPackageManager(e.has)
	_, sim, err := jobCommand(ctx, e, mgr, action, pkgs, ref)
	if err != nil {
		return nil, err
	}
	if sim == nil {
		return &pb.PackagePreview{Simulated: false}, nil
	}
	if packageManagerBusy(e, mgr) { // the same answer as a start, at once, instead of waiting for the lock
		return nil, status.Error(codes.FailedPrecondition, busyMessage)
	}
	out, runErr := e.run(ctx, sim[0], sim[1:]...)
	res := &pb.PackagePreview{Simulated: true}
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if len(res.Output) >= maxPreviewLines {
			break
		}
		if len(l) > maxLineLength {
			l = l[:maxLineLength] + "…"
		}
		res.Output = append(res.Output, l)
	}
	rems, ok := parseRemovals(mgr, out, runErr)
	if !ok {
		res.Refused = fmt.Sprintf("could not work out what this change would do (%s), so it would not be run", firstLine(string(out), runErr))
		return res, nil
	}
	if action == "downgrade" && res.Refused == "" {
		only := stillToPutBack(ctx, e, mgr, ref, pkgs)
		extra, why := otherChanges(mgr, out, only)
		switch {
		case len(only) == 0:
			res.Refused = alreadyBackMessage
		case why != "":
			res.Refused = fmt.Sprintf("could not check what else this change would do (%s), so it would not be run", why)
		case len(extra) > 0:
			res.Refused = fmt.Sprintf("this change would also change %s, which was not asked for, so nothing would be changed", strings.Join(extra, ", "))
		}
	}
	if action == "upgrade_only" && res.Refused == "" {
		previewUpgradeExtras(ctx, e, mgr, out, pkgs, rems, res)
	}
	for _, r := range rems {
		why := pc.protectedReason(r.name, r.version)
		res.Removals = append(res.Removals, &pb.PackageRemoval{Name: r.name, Version: r.version, KeptReason: why})
		if why != "" && res.Refused == "" {
			res.Refused = fmt.Sprintf("this change would also remove %s, which is kept installed: %s", r.name, why)
		}
	}
	return res, nil
}

// PreviewPackageJob shows what a package request would do, without doing it.
func (s *AgentService) PreviewPackageJob(ctx context.Context, req *pb.StartPackageJobRequest) (*pb.PackagePreview, error) {
	return agentJobs.previewFrom(ctx, realSysEnv(), req.GetAction(), req.GetPackages(), req.GetRestoreRef())
}

// previewUpgradeExtras fills in what an upgrade of the named packages would also change, split into packages that are
// installed (a restore point can put them back) and packages that would be installed new (it cannot remove them). It
// refuses when the dry run cannot be read or a name is not installed, as the real job would.
func previewUpgradeExtras(ctx context.Context, e sysEnv, mgr string, out []byte, names []string, rems []removal, res *pb.PackagePreview) {
	if m := notInstalledName.FindStringSubmatch(string(out)); m != nil {
		res.Refused = fmt.Sprintf("%s is not installed, so it cannot be upgraded", m[1])
		return
	}
	extra, why := extraChanges(mgr, out, names)
	if why != "" {
		res.Refused = fmt.Sprintf("could not check what else this upgrade would change (%s), so it would not be run", why)
		return
	}
	asked := map[string]bool{}
	for _, n := range names {
		asked[n] = true
	}
	for _, r := range rems {
		if !asked[r.name] {
			res.Refused = fmt.Sprintf("this upgrade would remove %s, which is not part of the plan and cannot be put back by a rollback", r.name)
			return
		}
	}
	if len(extra) == 0 {
		return
	}
	have, ok := allInstalled(ctx, e, mgr)
	if !ok {
		res.Refused = "could not read the installed packages to tell what else this upgrade would change, so it would not be run"
		return
	}
	installed := map[string]bool{}
	for k := range have {
		installed[strings.SplitN(k, ":", 2)[0]] = true
	}
	for _, n := range extra {
		if installed[n] {
			res.AlsoChanges = append(res.AlsoChanges, n)
		} else {
			res.AlsoInstalls = append(res.AlsoInstalls, n)
		}
	}
}
