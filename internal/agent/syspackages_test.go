package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func code(err error) codes.Code { return status.Code(err) }

func TestCheckPackageJob(t *testing.T) {
	c := protectCtx{}
	assert.NoError(t, checkPackageJob("install", []string{"nginx", "libssl3", "g++", "python3.11", "foo:amd64"}, c))
	assert.NoError(t, checkPackageJob("refresh", nil, c))
	assert.NoError(t, checkPackageJob("upgrade_all", nil, c))
	for _, bad := range [][]string{nil, {"-y"}, {"--allow-remove-essential"}, {"a b"}, {"a;rm"}, {"$(id)"}, {"../x"}, {""}, {"a\nb"}} {
		assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("install", bad, c)), bad)
	}
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("refresh", []string{"x"}, c)))
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("purge", []string{"x"}, c)))
	many := make([]string, 21)
	for i := range many {
		many[i] = "pkg"
	}
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("install", many, c)))
}

func TestProtectedPackages(t *testing.T) {
	c := protectCtx{kernelRelease: "6.1.0-18-arm64"}
	for _, p := range []string{
		"openssh-server", "openssh-sftp-server", "network-manager", "NetworkManager", "systemd", "systemd-sysv", "libsystemd0", "libpam-modules", "libpam0g",
		"dbus", "dbus-broker", "sudo", "apt", "dpkg", "dnf", "libc6", "initramfs-tools", "dracut", "grub-efi-arm64", "u-boot-rpi", "raspberrypi-bootloader",
		"raspberrypi-kernel", "linux-image-arm64", "linux-image-amd64", "linux-image-rpi-v8", "k3s", "k3s-selinux", "linux-image-6.1.0-18-arm64", "linux-modules-6.1.0-18-arm64",
	} {
		assert.Equal(t, codes.FailedPrecondition, code(checkPackageJob("remove", []string{"htop", p}, c)), p)
		assert.NoError(t, checkPackageJob("install", []string{p}, c), "installing "+p+" is fine")
	}
	// Old kernels may go, so upgrades and cleanups can drop them.
	assert.Empty(t, c.protectedReason("linux-image-6.1.0-17-arm64", ""))
	assert.Equal(t, "it is the running kernel", c.protectedReason("linux-image-6.1.0-18-arm64", ""))
	// Fedora names the kernel without its release; the version says which one.
	rpm := protectCtx{kernelRelease: "6.8.5-301.fc40.aarch64"}
	assert.Equal(t, "it is the running kernel", rpm.protectedReason("kernel-core", "6.8.5-301.fc40"))
	assert.Empty(t, rpm.protectedReason("kernel-core", "6.7.9-200.fc39"))
	assert.Empty(t, c.protectedReason("htop", ""))

	// A node that boots from the network also keeps its network storage tools.
	nb := protectCtx{netboot: true}
	for _, p := range []string{"open-iscsi", "iscsi-initiator-utils", "nfs-common", "nfs-utils", "multipath-tools", "rpcbind"} {
		assert.NotEmpty(t, nb.protectedReason(p, ""), p)
		assert.Empty(t, protectCtx{}.protectedReason(p, ""), p+" on an ordinary node")
	}
}

func TestPkgCommandPerManager(t *testing.T) {
	type want struct{ argv, sim []string }
	cases := map[string]want{
		"apt":    {[]string{"apt-get", "install", "-y", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", "DPkg::Lock::Timeout=60", "--no-remove", "htop"}, []string{"apt-get", "-s", "install", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", "DPkg::Lock::Timeout=60", "htop"}},
		"dnf":    {[]string{"dnf", "-y", "install", "htop"}, []string{"dnf", "--assumeno", "install", "htop"}},
		"apk":    {[]string{"apk", "add", "htop"}, []string{"apk", "add", "--simulate", "htop"}},
		"pacman": {[]string{"pacman", "-S", "--noconfirm", "--needed", "htop"}, nil},
		"zypper": {[]string{"zypper", "--non-interactive", "install", "htop"}, []string{"zypper", "--non-interactive", "install", "--dry-run", "htop"}},
	}
	for mgr, w := range cases {
		argv, sim, err := pkgCommand(mgr, "install", []string{"htop"})
		require.NoError(t, err)
		assert.Equal(t, w.argv, argv, mgr)
		assert.Equal(t, w.sim, sim, mgr)
	}
	_, sim, _ := pkgCommand("pacman", "remove", []string{"htop"})
	assert.Equal(t, []string{"pacman", "-Rp", "--print-format", "%n %v", "htop"}, sim)
	argv, sim, _ := pkgCommand("apt", "upgrade_all", nil)
	assert.Equal(t, "upgrade", argv[1])
	assert.Equal(t, []string{"apt-get", "-s", "upgrade"}, sim[:3])
	argv, sim, _ = pkgCommand("apt", "refresh", nil)
	assert.Equal(t, []string{"apt-get", "update", "-o", "DPkg::Lock::Timeout=60"}, argv)
	assert.Nil(t, sim)
	_, _, err := pkgCommand("pacman", "refresh", nil)
	assert.Equal(t, codes.FailedPrecondition, code(err), "never refresh pacman without upgrading")
	_, _, err = pkgCommand("", "install", []string{"x"})
	assert.Equal(t, codes.FailedPrecondition, code(err))
}

func TestParseRemovals(t *testing.T) {
	apt, ok := parseRemovals("apt", []byte("Reading package lists...\nRemv libfoo1 [1.2-3]\nRemv openssh-server [1:9.2]\nInst bar (1 stable)\n"), nil)
	require.True(t, ok)
	assert.Equal(t, []removal{{"libfoo1", "1.2-3"}, {"openssh-server", "1:9.2"}}, apt)
	_, ok = parseRemovals("apt", nil, errors.New("exit 100"))
	assert.False(t, ok, "a failed dry run is not a clean answer")

	dnf, ok := parseRemovals("dnf", []byte("Dependencies resolved.\n================\n Package        Arch   Version        Repository  Size\n================\nRemoving:\n libfoo         aarch64 1.0-1.fc40    @fedora    1 M\nRemoving dependent packages:\n openssh-server aarch64 9.6-1.fc40  @fedora 2 M\nTransaction Summary\n================\nRemove  2 Packages\nOperation aborted.\n"), errors.New("exit 1"))
	require.True(t, ok)
	assert.Equal(t, []removal{{"libfoo", "1.0-1.fc40"}, {"openssh-server", "9.6-1.fc40"}}, dnf)
	_, ok = parseRemovals("dnf", []byte("Error: Failed to download metadata"), errors.New("exit 1"))
	assert.False(t, ok)
	none, ok := parseRemovals("dnf", []byte("Nothing to do.\nComplete!\n"), nil)
	assert.True(t, ok)
	assert.Empty(t, none)

	apk, ok := parseRemovals("apk", []byte("(1/2) Purging openssh-server-9.6_p1-r0\n(2/2) Purging libfoo-1.2-r1\n"), nil)
	require.True(t, ok)
	assert.Equal(t, []removal{{"openssh-server", "9.6_p1-r0"}, {"libfoo", "1.2-r1"}}, apk)

	pac, ok := parseRemovals("pacman", []byte("htop 3.3.0-1\nlibfoo 1.0-2\n"), nil)
	require.True(t, ok)
	assert.Equal(t, []removal{{"htop", "3.3.0-1"}, {"libfoo", "1.0-2"}}, pac)

	zy, ok := parseRemovals("zypper", []byte("Loading repository data...\nThe following 2 packages are going to be REMOVED:\n  libfoo openssh\n\n2 packages to remove.\n"), nil)
	require.True(t, ok)
	assert.Equal(t, []removal{{"libfoo", ""}, {"openssh", ""}}, zy)
}

func simEnv(t *testing.T, out string, runErr error, bins ...string) sysEnv {
	e := fakeEnv(t, bins, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) { return []byte(out), runErr }
	return e
}

func TestSimulationRefusesWhatWouldRemoveProtectedPackages(t *testing.T) {
	ctx := context.Background()
	c := protectCtx{kernelRelease: "6.1.0-18-arm64"}
	sim := []string{"apt-get", "-s", "remove", "libfoo1"}
	// Removing a library takes the SSH server with it.
	err := simulate(ctx, simEnv(t, "Remv libfoo1 [1]\nRemv openssh-server [1]\n", nil), "apt", sim, c)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "openssh-server")
	// An upgrade that would drop the running kernel.
	err = simulate(ctx, simEnv(t, "Remv linux-image-6.1.0-18-arm64 [x]\n", nil), "apt", sim, c)
	assert.Contains(t, err.Error(), "running kernel")
	// Dropping an old kernel is fine, as is a harmless change.
	assert.NoError(t, simulate(ctx, simEnv(t, "Remv linux-image-6.1.0-17-arm64 [x]\nRemv libfoo1 [1]\n", nil), "apt", sim, c))
	// If the dry run fails, the change does not run.
	err = simulate(ctx, simEnv(t, "E: Unable to lock the administration directory", errors.New("exit 100")), "apt", sim, c)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "was not run")
	// Netboot adds the network storage packages.
	err = simulate(ctx, simEnv(t, "Remv open-iscsi [1]\n", nil), "apt", sim, protectCtx{netboot: true})
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.NoError(t, simulate(ctx, simEnv(t, "Remv open-iscsi [1]\n", nil), "apt", sim, protectCtx{}))
	assert.NoError(t, simulate(ctx, simEnv(t, "", nil), "pacman", nil, c), "no simulation needed")
}

func newJobs(t *testing.T, exec jobExec) *packageJobs {
	trustedUID = uint32(os.Getuid())
	return &packageJobs{exec: exec, dir: t.TempDir()}
}

func waitState(t *testing.T, j *packageJobs, e sysEnv, id string) string {
	t.Helper()
	require.Eventually(t, func() bool { s, _ := j.get(e, id, 0); return s != nil && s.State != jobRunning }, 3*time.Second, 5*time.Millisecond)
	s, _ := j.get(e, id, 0)
	return s.State
}

// aptEnv is a Debian-like node whose dry run is clean.
func aptEnv(t *testing.T) sysEnv {
	e := fakeEnv(t, []string{"apt-get"}, nil)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("Inst htop\n"), nil
	}
	return e
}

func TestPackageJobRunsAndPagesItsOutput(t *testing.T) {
	var got []string
	j := newJobs(t, func(_ context.Context, argv []string, out io.Writer) (int, error) {
		got = argv
		_, _ = out.Write([]byte("Reading package lists...\r\nSetting up htop\npartial"))
		return 0, nil
	})
	e := aptEnv(t)
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	assert.Equal(t, jobSucceeded, waitState(t, j, e, id))
	assert.Equal(t, "apt-get", got[0])
	assert.Equal(t, "htop", got[len(got)-1])

	s, err := j.get(e, "", 0)
	require.NoError(t, err)
	require.Len(t, s.Lines, 4)
	assert.True(t, strings.HasPrefix(s.Lines[0], "$ apt-get install -y"))
	assert.Equal(t, []string{"Reading package lists...", "Setting up htop", "partial"}, s.Lines[1:])
	assert.Equal(t, int32(4), s.NextLine)
	rest, _ := j.get(e, id, 2)
	assert.Equal(t, []string{"Setting up htop", "partial"}, rest.Lines)
	_, err = j.get(e, "nope", 0)
	assert.Equal(t, codes.NotFound, code(err))
}

func TestPackageJobFailureOneAtATimeAndLockMessage(t *testing.T) {
	release := make(chan struct{})
	j := newJobs(t, func(_ context.Context, _ []string, out io.Writer) (int, error) {
		<-release
		_, _ = out.Write([]byte("E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 812 (unattended-upgr)\n"))
		return 100, nil
	})
	e := aptEnv(t)
	id, err := j.start(context.Background(), e, "install", []string{"nosuch"}, false)
	require.NoError(t, err)
	_, err = j.start(context.Background(), e, "refresh", nil, false)
	assert.Equal(t, codes.FailedPrecondition, code(err), "a second job is refused while one runs")
	close(release)
	assert.Equal(t, jobFailed, waitState(t, j, e, id))
	s, _ := j.get(e, id, 0)
	assert.Equal(t, int32(100), s.ExitCode)
	assert.Contains(t, s.Error, "another package manager is running", "not just 'exited with code 100'")
}

func TestStartRefusesWhenAnotherPackageManagerHoldsTheLock(t *testing.T) {
	e := fakeEnv(t, []string{"pacman"}, nil)
	writeFile(t, e.fs.root, "var/lib/pacman/db.lck", "")
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	_, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "another package manager")

	// apt: a held flock on the dpkg lock.
	e2 := aptEnv(t)
	lock := filepath.Join(e2.fs.root, "var/lib/dpkg/lock-frontend")
	require.NoError(t, os.MkdirAll(filepath.Dir(lock), 0o755))
	f, err := os.Create(lock)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	assert.True(t, packageManagerBusy(e2, "apt"))
	_, err = newJobs(t, nil).start(context.Background(), e2, "refresh", nil, false)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	assert.False(t, packageManagerBusy(e2, "apt"))
}

func TestUpgradeAllNeedsConfirmationOnANetbootNode(t *testing.T) {
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	e := aptEnv(t)
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.9:/pi / nfs rw 0 0\n")
	_, err := j.start(context.Background(), e, "upgrade_all", nil, false)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "boots from the network")
	id, err := j.start(context.Background(), e, "upgrade_all", nil, true)
	require.NoError(t, err)
	waitState(t, j, e, id)
	id, err = j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	waitState(t, j, e, id)
}

func TestJobRefusedByTheSimulationNeverStarts(t *testing.T) {
	ran := false
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { ran = true; return 0, nil })
	e := fakeEnv(t, []string{"apt-get"}, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Remv libpam-modules [1]\n"), nil
	}
	_, err := j.start(context.Background(), e, "remove", []string{"libfoo"}, false)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.False(t, ran)
	_, err = j.get(e, "", 0)
	assert.Equal(t, codes.NotFound, code(err), "no job was created")
}

func TestJobOutputIsCapped(t *testing.T) {
	j := newJobs(t, func(_ context.Context, _ []string, out io.Writer) (int, error) {
		_, _ = out.Write([]byte(strings.Repeat("x\n", maxJobLines+50)))
		_, _ = out.Write([]byte(strings.Repeat("y", maxLineLength*2) + "\n"))
		return 0, nil
	})
	e := fakeEnv(t, []string{"apk"}, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	id, err := j.start(context.Background(), e, "refresh", nil, false)
	require.NoError(t, err)
	waitState(t, j, e, id)
	s, _ := j.get(e, id, 0)
	assert.Len(t, s.Lines, maxJobLines)
	assert.Greater(t, s.NextLine, int32(maxJobLines), "line numbers keep counting after old lines are dropped")
	assert.LessOrEqual(t, len(s.Lines[len(s.Lines)-1]), maxLineLength+len("…"))
}

func TestAJobRunningWhenTheAgentStoppedIsMarkedInterrupted(t *testing.T) {
	release := make(chan struct{})
	j := newJobs(t, func(_ context.Context, _ []string, out io.Writer) (int, error) { <-release; return 0, nil })
	e := aptEnv(t)
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	// The agent restarts: a new process reads the same directory.
	restarted := &packageJobs{exec: nil, dir: j.dir}
	s, err := restarted.get(e, "", 0)
	require.NoError(t, err)
	assert.Equal(t, id, s.JobId)
	assert.Equal(t, jobInterrupted, s.State)
	assert.Contains(t, s.Error, "lost")
	close(release)
	waitState(t, j, e, id) // let the goroutine finish before the temp dir goes
}

func TestSystemdJobSurvivesAgentRestart(t *testing.T) {
	pollEveryNs.Store(int64(10 * time.Millisecond))
	defer pollEveryNs.Store(int64(2 * time.Second))
	e := fakeEnv(t, []string{"apt-get", "systemd-run", "systemctl", "awk", "sort"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	var startedMu sync.Mutex
	var started []string
	var active atomic.Bool
	active.Store(true)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemd-run":
			startedMu.Lock()
			started = append([]string{name}, args...)
			startedMu.Unlock()
			return nil, nil
		case name == "systemctl":
			if active.Load() {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), nil
		}
		return []byte("Inst htop\n"), nil // the dry run
	}
	j := newJobs(t, nil)
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)

	// It runs as its own unit, away from the agent's process tree, with the safe settings.
	startedMu.Lock()
	got := append([]string(nil), started...)
	startedMu.Unlock()
	joined := strings.Join(got, " ")
	assert.Contains(t, joined, "--unit pi-pkg-"+id)
	assert.Contains(t, joined, "NEEDRESTART_MODE=l")
	assert.Contains(t, joined, "StandardOutput=append:"+j.logPath(id))
	assert.Contains(t, joined, "RuntimeMaxSec=")
	assert.NotContains(t, joined, "SIGKILL")
	assert.Equal(t, j.scriptPath(id), got[len(got)-1], "the job is a script in the jobs folder, not a shell string")
	assert.Contains(t, joined, "TimeoutStopSec=1800", "systemd waits as long as the direct mode does before SIGKILL")
	script, err := os.ReadFile(j.scriptPath(id))
	require.NoError(t, err)
	assert.Contains(t, string(script), "'apt-get' '-s' 'install'", "the plan is checked again inside the job")
	assert.Contains(t, string(script), "'--no-remove' 'htop'")

	// The agent restarts while the unit is still active: the new agent follows it.
	restarted := &packageJobs{dir: j.dir}
	s, err := restarted.get(e, "", 0)
	require.NoError(t, err)
	assert.Equal(t, jobRunning, s.State)

	// The unit finishes; the wrapper wrote the exit code.
	require.NoError(t, os.WriteFile(restarted.logPath(id), []byte("$ apt-get install htop\nSetting up htop\n"), 0o600))
	require.NoError(t, os.WriteFile(restarted.exitPath(id), []byte("0\n"), 0o600))
	active.Store(false)
	assert.Equal(t, jobSucceeded, waitState(t, restarted, e, id))

	// A job whose unit vanished without an exit code was lost, not failed or succeeded.
	e2 := fakeEnv(t, []string{"apt-get", "systemd-run", "systemctl", "awk", "sort"}, nil)
	writeFile(t, e2.fs.root, "run/systemd/system/.keep", "")
	e2.run = e.run
	j2 := newJobs(t, nil)
	id2, err := j2.start(context.Background(), e2, "refresh", nil, false)
	require.NoError(t, err)
	assert.Equal(t, jobInterrupted, waitState(t, j2, e2, id2))
}

func TestRealJobExecReportsExitCodesAndWaitsAfterSIGTERM(t *testing.T) {
	var sb strings.Builder
	code, err := realJobExec(context.Background(), []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, &sb)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Contains(t, sb.String(), "out")
	assert.Contains(t, sb.String(), "err")
	_, err = realJobExec(context.Background(), []string{"/nonexistent-binary"}, io.Discard)
	assert.Error(t, err)

	// On a timeout the job gets SIGTERM and is left to finish its step: no SIGKILL.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sb.Reset()
	start := time.Now()
	c, err := realJobExec(ctx, []string{"sh", "-c", `trap 'echo term-seen; sleep 1; echo finished-cleanly; exit 0' TERM; sleep 30 & wait`}, &sb)
	require.NoError(t, err)
	assert.Equal(t, 0, c)
	assert.Contains(t, sb.String(), "term-seen")
	assert.Contains(t, sb.String(), "finished-cleanly", "the job was allowed to finish its step after SIGTERM")
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestLockReason(t *testing.T) {
	assert.NotEmpty(t, lockReason("E: Could not get lock /var/lib/dpkg/lock-frontend"))
	assert.NotEmpty(t, lockReason("error: failed to init transaction (unable to lock database)\nerror: could not lock database: File exists db.lck"))
	assert.NotEmpty(t, lockReason("Another app is currently holding the yum lock; waiting for it to exit..."))
	assert.NotEmpty(t, lockReason("System management is locked by the application with pid 1234"))
	assert.Empty(t, lockReason("E: Unable to locate package nosuch"))
}

func TestJobScriptStopsWhenThePlanChangedAfterTheCheck(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	j := newJobs(t, nil)
	bin := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	extra := filepath.Join(t.TempDir(), "extra")
	fake := "#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = -s ]; then echo 'Inst htop'; [ -e " + extra + " ] && echo 'Remv openssh-server [1]'; exit 0; fi; done\necho real >> " + ran + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "apt-get"), []byte(fake), 0o755))
	job := &pkgJob{ID: "9-1"}
	argv, sim, err := pkgCommand("apt", "install", []string{"htop"})
	require.NoError(t, err)
	plan := planNames("apt", "Inst htop\n") // what the first dry run showed: nothing removed
	require.NoError(t, os.WriteFile(j.planPath(job.ID), []byte(plan), 0o600))
	require.NoError(t, os.WriteFile(j.scriptPath(job.ID), []byte(j.jobScript(job, "apt", argv, sim)), 0o700))
	run := func() (string, error) {
		cmd := exec.Command("sh", j.scriptPath(job.ID))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// Nothing changed: the command runs and its exit code is recorded.
	_, err = run()
	require.NoError(t, err)
	assert.FileExists(t, ran)
	b, _ := os.ReadFile(j.exitPath(job.ID))
	assert.Equal(t, "0", strings.TrimSpace(string(b)))
	require.NoError(t, os.Remove(ran))

	// The lists changed in between: now it would also remove openssh-server.
	require.NoError(t, os.WriteFile(extra, nil, 0o600))
	out, err := run()
	require.Error(t, err)
	assert.Contains(t, out, planChangedLine)
	assert.NoFileExists(t, ran, "the real command never ran")
	b, _ = os.ReadFile(j.exitPath(job.ID))
	assert.Equal(t, "75", strings.TrimSpace(string(b)))
	assert.Contains(t, changedReason(out), "nothing was run")
}

func TestDirectJobStopsWhenThePlanChanged(t *testing.T) {
	ran := false
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { ran = true; return 0, nil })
	e := fakeEnv(t, []string{"apt-get"}, nil)
	var calls atomic.Int32
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			return []byte("Inst htop\n"), nil
		}
		return []byte("Inst htop\nRemv libfoo1 [1]\n"), nil // changed after the first check
	}
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	assert.Equal(t, jobFailed, waitState(t, j, e, id))
	assert.False(t, ran)
	s, _ := j.get(e, id, 0)
	assert.Contains(t, s.Error, "nothing was run")
}

func TestNoRemoveBlockIsExplained(t *testing.T) {
	assert.Contains(t, changedReason("E: Packages need to be removed but remove is disabled."), "needs to remove other packages")
}

func TestDnfIsToldWhatItMayNeverRemove(t *testing.T) {
	e := fakeEnv(t, []string{"dnf", "rpm"}, nil)
	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		return []byte("openssh-server\nhtop\nsystemd\nsystemd\nk3s\n"), nil
	}
	names := installedProtected(context.Background(), e, protectCtx{})
	assert.Equal(t, []string{"k3s", "openssh-server", "systemd"}, names)
	argv := withDnfProtection([]string{"dnf", "-y", "install", "htop"}, names)
	assert.Equal(t, []string{"dnf", "--setopt=protected_packages=k3s,openssh-server,systemd", "-y", "install", "htop"}, argv)
	assert.Equal(t, []string{"dnf", "-y"}, withDnfProtection([]string{"dnf", "-y"}, nil))
}

func TestJobFolderMustBeAPlainPrivateFolderOwnedByTheAgent(t *testing.T) {
	trustedUID = uint32(os.Getuid())
	root := t.TempDir()
	good := filepath.Join(root, "jobs")
	require.NoError(t, ensureJobDir(good))
	require.NoError(t, ensureJobDir(good), "an existing good folder is fine")

	loose := filepath.Join(root, "loose")
	require.NoError(t, os.Mkdir(loose, 0o755))
	require.NoError(t, os.Chmod(loose, 0o777))
	assert.ErrorContains(t, ensureJobDir(loose), "written by other users")
	groupW := filepath.Join(root, "group")
	require.NoError(t, os.Mkdir(groupW, 0o700))
	require.NoError(t, os.Chmod(groupW, 0o770))
	assert.Error(t, ensureJobDir(groupW))

	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(good, link))
	assert.ErrorContains(t, ensureJobDir(link), "not a plain folder")

	trustedUID = uint32(os.Getuid()) + 1
	assert.ErrorContains(t, ensureJobDir(good), "not owned")
	trustedUID = uint32(os.Getuid())

	// Job files are never created through a link planted in the folder.
	target := filepath.Join(root, "victim")
	require.NoError(t, os.Symlink(target, filepath.Join(good, "x.log")))
	require.NoError(t, writeNew(filepath.Join(good, "x.log"), []byte("hi"), 0o600), "a planted link is replaced, not followed")
	assert.NoFileExists(t, target)
	require.NoError(t, os.Symlink(target, filepath.Join(good, "y.log")))
	_, err := os.OpenFile(filepath.Join(good, "y.log"), os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	assert.Error(t, err)

	// A start on a bad folder is refused and runs nothing.
	e := aptEnv(t)
	j := &packageJobs{exec: func(context.Context, []string, io.Writer) (int, error) { t.Fatal("ran"); return 0, nil }, dir: loose}
	_, err = j.start(context.Background(), e, "refresh", nil, false)
	assert.Equal(t, codes.Internal, code(err))
}

func TestAJobThatIgnoresSIGTERMIsKilledOnlyAfterTheGrace(t *testing.T) {
	killGrace = 700 * time.Millisecond
	defer func() { killGrace = killGraceDefault }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	c, err := realJobExec(ctx, []string{"sh", "-c", `trap '' TERM; while :; do sleep 1; done`}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, -1, c, "killed by a signal")
	took := time.Since(start)
	assert.GreaterOrEqual(t, took, 800*time.Millisecond, "not killed at the time limit")
	assert.Less(t, took, 10*time.Second)
}

func TestStartWhileAJobRunsSaysWhenItStartedAndIfItWasAskedToStop(t *testing.T) {
	release := make(chan struct{})
	j := newJobs(t, func(_ context.Context, _ []string, _ io.Writer) (int, error) { <-release; return 0, nil })
	e := aptEnv(t)
	id, err := j.start(context.Background(), e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	_, err = j.start(context.Background(), e, "refresh", nil, false)
	assert.ErrorContains(t, err, "running since")
	assert.NotContains(t, err.Error(), "asked to stop")

	j.mu.Lock()
	j.cur.Started = time.Now().Add(-jobMaxRuntime - time.Minute)
	j.mu.Unlock()
	_, err = j.start(context.Background(), e, "refresh", nil, false)
	assert.ErrorContains(t, err, "asked to stop")
	assert.ErrorContains(t, err, "killed")
	close(release)
	waitState(t, j, e, id)
}

func TestOldJobsArePrunedAndBigLogsAreReadFromTheEnd(t *testing.T) {
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	e := fakeEnv(t, []string{"apk"}, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	var last string
	for i := 0; i < keepJobs+5; i++ {
		id, err := j.start(context.Background(), e, "refresh", nil, false)
		require.NoError(t, err)
		waitState(t, j, e, id)
		j.mu.Lock()
		j.cur.Started = time.Now().Add(time.Duration(i) * time.Second)
		j.save(j.cur)
		j.mu.Unlock()
		last = id
		time.Sleep(2 * time.Millisecond)
	}
	metas, _ := filepath.Glob(filepath.Join(j.dir, "*.json"))
	assert.LessOrEqual(t, len(metas), keepJobs)
	assert.FileExists(t, j.metaPath(last), "the newest job is kept")

	// A log far past the tail window: the end is shown and the count stays right.
	var big strings.Builder
	n := (tailBytes / 20) * 3
	for i := 0; i < n; i++ {
		big.WriteString("line " + strings.Repeat("x", 12) + "\n")
	}
	require.NoError(t, os.WriteFile(j.logPath(last), []byte(big.String()), 0o600))
	lines, total := j.readLines(last)
	assert.Equal(t, n, total)
	assert.LessOrEqual(t, len(lines), maxJobLines)
	assert.Equal(t, "line "+strings.Repeat("x", 12), lines[len(lines)-1])
	s, err := j.get(e, last, 0)
	require.NoError(t, err)
	assert.Equal(t, clampInt32(n), s.NextLine)
	assert.LessOrEqual(t, len(s.Lines), maxJobLines)
}

// The files in testdata/dryrun are the real output of each package manager's
// own dry run, captured in debian:12, fedora:41, opensuse/leap:15.6,
// archlinux and alpine:3.20 containers (apt-get -s, dnf --assumeno,
// zypper --dry-run, pacman -Rp, apk --simulate). dnf-remove1 and -remove2 are
// the same dry run on two occasions: stdout and stderr came out in a
// different order.
func fixture(t *testing.T, name string) string {
	b, err := os.ReadFile(filepath.Join("testdata", "dryrun", name))
	require.NoError(t, err)
	return string(b)
}

func TestRealDryRunOutputIsUnderstood(t *testing.T) {
	cases := []struct {
		mgr, file string
		names     []string
	}{
		{"apt", "apt-remove1.txt", []string{"perl-base"}},
		{"dnf", "dnf-remove1.txt", []string{"vim-data", "vim-minimal"}},
		{"dnf", "dnf-remove2.txt", []string{"vim-data", "vim-minimal"}},
		{"zypper", "zypper-remove1.txt", []string{"libzypp", "zypper"}},
		{"pacman", "pacman-remove1.txt", []string{"base"}},
		{"apk", "apk-remove1.txt", []string{"apk-tools", "ca-certificates-bundle", "libcrypto3", "libssl3", "ssl_client", "zlib"}},
	}
	for _, c := range cases {
		out := fixture(t, c.file)
		rems, ok := parseRemovals(c.mgr, []byte(out), nil)
		require.True(t, ok, c.file)
		var got []string
		for _, r := range rems {
			got = append(got, r.name)
		}
		sort.Strings(got)
		assert.Equal(t, c.names, got, c.file)
		assert.Equal(t, strings.Join(c.names, "\n")+"\n", planNames(c.mgr, out), c.file)
	}
	// What the real tools refuse to plan is not a plan.
	_, ok := parseRemovals("dnf", []byte("Failed to resolve the transaction:\nProblem: installed package x requires y\n"), errors.New("exit 1"))
	assert.False(t, ok)
	_, ok = parseRemovals("pacman", []byte("error: failed to prepare transaction (could not satisfy dependencies)\n:: removing bash breaks dependency 'bash' required by audit\n"), errors.New("exit 1"))
	assert.False(t, ok)
	_, ok = parseRemovals("apt", []byte("E: Essential packages were removed and -y was used without --allow-remove-essential.\n"), errors.New("exit 100"))
	assert.False(t, ok)
}

// The job's script uses awk and sort; Go uses parseRemovals. They must agree on real output.
func TestScriptExtractionAgreesWithGoOnRealOutput(t *testing.T) {
	for _, p := range []string{"awk", "sort", "sh"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("no " + p)
		}
	}
	files := map[string]string{"apt": "apt-remove1.txt", "dnf": "dnf-remove1.txt", "zypper": "zypper-remove1.txt", "pacman": "pacman-remove1.txt", "apk": "apk-remove1.txt"}
	for mgr, file := range files {
		cmd := exec.Command("sh", "-c", "awk "+shQuote(planAwk[mgr])+" "+shQuote(filepath.Join("testdata", "dryrun", file))+" | sort -u")
		out, err := cmd.Output()
		require.NoError(t, err, mgr)
		assert.Equal(t, planNames(mgr, fixture(t, file)), string(out), mgr)
	}
	// And on dnf's reordered output, the removals are still the same.
	a, b := fixture(t, "dnf-remove1.txt"), fixture(t, "dnf-remove2.txt")
	assert.NotEqual(t, a, b, "the two real runs differ as text")
	assert.Equal(t, planNames("dnf", a), planNames("dnf", b))
}

func TestPlanIgnoresNoiseButNotRemovals(t *testing.T) {
	zy := fixture(t, "zypper-remove1.txt")
	noisy := strings.Replace(zy, "-18.5 MiB", "-18.7 MiB", -1) + "Download speed 1.2 MiB/s, 13:42:07\n"
	assert.Equal(t, planNames("zypper", zy), planNames("zypper", noisy))
	more := strings.Replace(zy, "libzypp zypper", "libzypp openssh zypper", 1)
	assert.NotEqual(t, planNames("zypper", zy), planNames("zypper", more))
	pac := fixture(t, "pacman-remove1.txt")
	assert.Equal(t, planNames("pacman", pac), planNames("pacman", "warning: database file for 'core' does not exist\n"+pac))
}

func TestScriptCapsTheLogButNeverStopsThePackageManager(t *testing.T) {
	for _, p := range []string{"awk", "sort", "sh"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("no " + p)
		}
	}
	maxLogWrite = 2000
	defer func() { maxLogWrite = 64 << 20 }()
	j := newJobs(t, nil)
	bin := t.TempDir()
	done := filepath.Join(t.TempDir(), "done")
	fake := "#!/bin/sh\ni=0; while [ $i -lt 3000 ]; do echo \"line $i of output\"; i=$((i+1)); done\necho finished > " + done + "\nexit 7\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "pacman"), []byte(fake), 0o755))
	job := &pkgJob{ID: "8-1"}
	require.NoError(t, os.WriteFile(j.scriptPath(job.ID), []byte(j.jobScript(job, "pacman", []string{"pacman", "-S", "x"}, nil)), 0o700))
	cmd := exec.Command("sh", j.scriptPath(job.ID))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, _ := cmd.CombinedOutput()
	assert.FileExists(t, done, "the package manager ran to the end")
	assert.Less(t, len(out), 4000)
	assert.Contains(t, string(out), "output cut here")
	assert.Contains(t, string(out), "line 0 of output")
	b, _ := os.ReadFile(j.exitPath(job.ID))
	assert.Equal(t, "7", strings.TrimSpace(string(b)), "its exit code is kept")

	var sb strings.Builder
	cw := &cappedWriter{w: &sb, left: 10}
	n, err := cw.Write([]byte("0123456789abcdef"))
	require.NoError(t, err)
	assert.Equal(t, 16, n)
	n, err = cw.Write([]byte("more"))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Contains(t, sb.String(), "0123456789")
	assert.NotContains(t, sb.String(), "abcdef")
	assert.Contains(t, sb.String(), "output cut here")
}

// Runs the job's script inside each real package manager's container: the
// plan check must pass when nothing changed and stop the job when it did.
// Needs docker and network access to the images, so it only runs when
// PI_PKG_CONTAINERS=1 (go test ./internal/agent -run RealPackageManagers).
func TestScriptInRealPackageManagers(t *testing.T) {
	if os.Getenv("PI_PKG_CONTAINERS") != "1" {
		t.Skip("set PI_PKG_CONTAINERS=1 to run against docker images")
	}
	cases := []struct {
		image, mgr string
		sim        []string
	}{
		{"debian:12", "apt", []string{"apt-get", "-s", "remove", "--allow-remove-essential", "-y", "perl-base"}},
		{"fedora:41", "dnf", []string{"dnf", "--assumeno", "remove", "vim-minimal"}},
		{"opensuse/leap:15.6", "zypper", []string{"zypper", "--non-interactive", "remove", "--dry-run", "zypper", "libzypp"}},
		{"archlinux:latest", "pacman", []string{"pacman", "-Rp", "--print-format", "%n %v", "base"}},
		{"alpine:3.20", "apk", []string{"apk", "del", "--simulate", "apk-tools"}},
	}
	for _, c := range cases {
		dir := t.TempDir()
		j := &packageJobs{dir: "/s"}
		job := &pkgJob{ID: c.mgr}
		require.NoError(t, os.WriteFile(filepath.Join(dir, c.mgr+".sh"), []byte(j.jobScript(job, c.mgr, []string{"echo", "REAL-RAN"}, c.sim)), 0o755))
		// The first plan is made by the same awk the agent's Go code is tested against.
		first := "sh -c " + shQuote(shJoin(c.sim)+" 2>&1 | awk "+shQuote(planAwk[c.mgr])+" | sort -u > /s/"+c.mgr+".plan")
		run := func(cmd string) string {
			out, _ := exec.Command("docker", "run", "--rm", "-e", "LC_ALL=C", "-v", dir+":/s", c.image, "sh", "-c", cmd).CombinedOutput()
			return string(out)
		}
		out := run(first + "; sh /s/" + c.mgr + ".sh; echo exit=$?")
		assert.Contains(t, out, "REAL-RAN", c.image+": "+out)
		assert.Contains(t, out, "exit=0", c.image)
		out = run("echo somethingelse > /s/" + c.mgr + ".plan; sh /s/" + c.mgr + ".sh; echo exit=$?")
		assert.Contains(t, out, planChangedLine, c.image)
		assert.NotContains(t, out, "REAL-RAN", c.image)
		assert.Contains(t, out, "exit=75", c.image)
	}
}

func TestPreviewListsEverythingTheChangeWouldRemove(t *testing.T) {
	e := fakeEnv(t, []string{"apt-get"}, nil)
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Reading package lists...\nRemv libfoo1 [1.2]\nRemv openssh-server [1:9.2]\nRemv htop [3]\n"), nil
	}
	j := newJobs(t, nil)
	p, err := j.preview(context.Background(), e, "remove", []string{"libfoo1"})
	require.NoError(t, err)
	assert.True(t, p.Simulated)
	require.Len(t, p.Removals, 3)
	assert.Equal(t, "libfoo1", p.Removals[0].Name)
	assert.Empty(t, p.Removals[0].KeptReason)
	assert.NotEmpty(t, p.Removals[1].KeptReason, "the protected one is marked")
	assert.Contains(t, p.Refused, "openssh-server")
	assert.Contains(t, p.Output, "Remv htop [3]")

	// A dry run that fails is reported, not shown as an empty change.
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("E: Unable to locate package nosuch\n"), errors.New("exit 100")
	}
	p, err = j.preview(context.Background(), e, "install", []string{"nosuch"})
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "could not work out")

	// Requests that are never allowed are refused before anything runs.
	_, err = j.preview(context.Background(), e, "remove", []string{"openssh-server"})
	assert.Equal(t, codes.FailedPrecondition, code(err))
	_, err = j.preview(context.Background(), e, "install", []string{"--force"})
	assert.Equal(t, codes.InvalidArgument, code(err))

	// A manager that cannot simulate says so.
	pe := fakeEnv(t, []string{"pacman"}, nil)
	p, err = j.preview(context.Background(), pe, "install", []string{"htop"})
	require.NoError(t, err)
	assert.False(t, p.Simulated)
}

const dnf4Wrapped = `Dependencies resolved.
================================================================================
 Package                    Arch        Version             Repository     Size
================================================================================
Removing:
 libfoo                     x86_64      1.0-1.fc40          @fedora       1.0 M
Removing dependent packages:
 openssh-server-with-a-really-long-package-name-that-wraps
                            x86_64      9.6-1.fc40          @fedora       2.0 M
 htop                       x86_64      3.3-1.fc40          @fedora       1.0 M

Transaction Summary
================================================================================
Remove  3 Packages

Operation aborted.
`

func TestDnf4WrappedNamesDoNotShowTheArchitectureAsAPackage(t *testing.T) {
	rems, ok := parseRemovals("dnf", []byte(dnf4Wrapped), errors.New("exit 1"))
	require.True(t, ok)
	var names []string
	for _, r := range rems {
		names = append(names, r.name)
	}
	assert.Equal(t, []string{"libfoo", "openssh-server-with-a-really-long-package-name-that-wraps", "htop"}, names)
	assert.Equal(t, "9.6-1.fc40", rems[1].version)
	assert.Equal(t, planNames("dnf", dnf4Wrapped), "htop\nlibfoo\nopenssh-server-with-a-really-long-package-name-that-wraps\n")

	// The long, protected name is still caught.
	e := simEnv(t, dnf4Wrapped, errors.New("exit 1"))
	err := simulate(context.Background(), e, "dnf", []string{"dnf", "--assumeno", "remove", "libfoo"}, protectCtx{})
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "openssh-server-with-a-really-long")

	// The script's awk reads it the same way.
	if _, err := exec.LookPath("awk"); err == nil {
		cmd := exec.Command("sh", "-c", "awk "+shQuote(planAwk["dnf"])+" | sort -u")
		cmd.Stdin = strings.NewReader(dnf4Wrapped)
		out, err := cmd.Output()
		require.NoError(t, err)
		assert.Equal(t, planNames("dnf", dnf4Wrapped), string(out))
	}
}

func TestScriptWithoutAwkRunsNothing(t *testing.T) {
	j := newJobs(t, nil)
	bin := t.TempDir() // a PATH with nothing in it: no awk, no sort
	ran := filepath.Join(t.TempDir(), "ran")
	job := &pkgJob{ID: "7-7"}
	argv, sim, err := pkgCommand("apk", "remove", []string{"htop"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(j.scriptPath(job.ID), []byte(j.jobScript(job, "apk", []string{"touch", ran}, sim)), 0o700))
	_ = argv
	cmd := exec.Command("/bin/sh", j.scriptPath(job.ID))
	cmd.Env = []string{"PATH=" + bin}
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "awk and sort are needed")
	assert.NoFileExists(t, ran)
	b, _ := os.ReadFile(j.exitPath(job.ID))
	assert.Equal(t, "76", strings.TrimSpace(string(b)))

	// A start on such a node is refused the same way, before anything is created.
	e := fakeEnv(t, []string{"apk", "systemd-run", "systemctl"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("(1/1) Purging htop (1)\n"), nil
	}
	_, err = j.start(context.Background(), e, "remove", []string{"htop"}, false)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "awk and sort")
}

func TestAnEmptyExitCodeFileCountsAsAFailure(t *testing.T) {
	j := newJobs(t, nil)
	bin := t.TempDir()
	job := &pkgJob{ID: "6-6"}
	// A manager that leaves no exit code behind: the shell is killed before it can write it.
	script := j.jobScript(job, "pacman", []string{"sh", "-c", "exit 0"}, nil)
	script = strings.Replace(script, `echo "$?" >`, `: >`, 1) // writes an empty code file
	require.NoError(t, os.WriteFile(j.scriptPath(job.ID), []byte(script), 0o700))
	cmd := exec.Command("/bin/sh", j.scriptPath(job.ID))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH") + ":" + bin}
	_, err := cmd.CombinedOutput()
	require.Error(t, err)
	b, _ := os.ReadFile(j.exitPath(job.ID))
	assert.Equal(t, "1", strings.TrimSpace(string(b)))
}

func TestPreviewAnswersAtOnceWhileAnotherPackageManagerHoldsTheLock(t *testing.T) {
	e := fakeEnv(t, []string{"pacman"}, nil)
	writeFile(t, e.fs.root, "var/lib/pacman/db.lck", "")
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("the dry run must not wait for the lock")
		return nil, nil
	}
	_, err := newJobs(t, nil).preview(context.Background(), e, "remove", []string{"htop"})
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "another package manager")
}

func TestUpgradeOnlyCommandsOnAptAndDnf(t *testing.T) {
	argv, sim, err := pkgCommand("apt", "upgrade_only", []string{"openssl", "libc6"})
	require.NoError(t, err)
	assert.Equal(t, []string{"apt-get", "install", "-y", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", "DPkg::Lock::Timeout=60", "--only-upgrade", "--no-remove", "openssl", "libc6"}, argv)
	assert.Equal(t, []string{"apt-get", "-s", "install", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "-o", "DPkg::Lock::Timeout=60", "--only-upgrade", "openssl", "libc6"}, sim)
	argv, sim, err = pkgCommand("dnf", "upgrade_only", []string{"openssl"})
	require.NoError(t, err)
	assert.Equal(t, []string{"dnf", "-y", "upgrade", "openssl"}, argv)
	assert.Equal(t, []string{"dnf", "--assumeno", "upgrade", "openssl"}, sim)
	for _, mgr := range []string{"apk", "pacman", "zypper"} {
		_, _, err = pkgCommand(mgr, "upgrade_only", []string{"openssl"})
		assert.Equal(t, codes.FailedPrecondition, code(err), mgr)
	}
}

func TestUpgradeOnlyRefusesAPlanThatPullsInOtherPackages(t *testing.T) {
	ran := false
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { ran = true; return 0, nil })
	e := aptEnv(t)
	// openssl pulls in a new kernel and a database package that nobody planned or saved
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Inst openssl [3.1] (3.0 repo [arm64])\nInst linux-image-6.1 (6.1 repo [arm64])\nInst postgresql-16 [16.2] (16.1 repo [arm64])\nConf openssl (3.0 repo [arm64])\n"), nil
	}
	_, err := j.start(context.Background(), e, "upgrade_only", []string{"openssl"}, false)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "linux-image-6.1, postgresql-16")
	assert.Contains(t, err.Error(), "nothing was changed")
	assert.False(t, ran, "nothing may run")
	_, err = j.get(e, "", 0)
	assert.Equal(t, codes.NotFound, code(err), "no job was created")

	// the same names alone are fine, and a named package that is already current does not matter
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Inst openssl [3.1] (3.0 repo [arm64])\nConf openssl (3.0 repo [arm64])\n"), nil
	}
	id, err := j.start(context.Background(), e, "upgrade_only", []string{"openssl", "libc6"}, false)
	require.NoError(t, err)
	waitState(t, j, e, id)
	assert.True(t, ran)

	// a dry run that cannot be read is not "nothing else changes"
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Remv gone [1]\nPurg x [2]\n"), nil
	}
	_, err = j.start(context.Background(), e, "upgrade_only", []string{"openssl"}, false)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
}

func TestUpgradeOnlyNeedsConfirmationOnANetbootNode(t *testing.T) {
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	e := aptEnv(t)
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Inst openssl [3.1] (3.0 repo [arm64])\n"), nil
	}
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.9:/pi / nfs rw 0 0\n")
	_, err := j.start(context.Background(), e, "upgrade_only", []string{"openssl"}, false)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "boots from the network")
	id, err := j.start(context.Background(), e, "upgrade_only", []string{"openssl"}, true)
	require.NoError(t, err)
	waitState(t, j, e, id)
}

func TestUpgradeOnlyTakesUpToTheLimitInOneJob(t *testing.T) {
	var many []string
	for i := 0; i < maxUpgradeNames; i++ {
		many = append(many, fmt.Sprintf("pkg%d", i))
	}
	assert.NoError(t, checkPackageJob("upgrade_only", many, protectCtx{}))
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("upgrade_only", append(many, "one-more"), protectCtx{})))
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("upgrade_only", nil, protectCtx{})))
	assert.Equal(t, codes.InvalidArgument, code(checkPackageJob("install", many[:maxJobPackages+1], protectCtx{})), "install keeps its own limit")
}

func TestUpgradeOnlyRefusesANameThatIsNotInstalled(t *testing.T) {
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	e := aptEnv(t)
	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Skipping typo-pkg, it is not installed and only upgrades are requested.\n"), nil
	}
	_, err := j.start(context.Background(), e, "upgrade_only", []string{"typo-pkg"}, false)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, code(err))
	assert.Contains(t, err.Error(), "typo-pkg is not installed")
}

// previewJobs is an apt node whose installed list and dry run answer with the given text.
func previewJobs(t *testing.T, installed, dryRun string) (*packageJobs, sysEnv) {
	t.Helper()
	j := newJobs(t, func(context.Context, []string, io.Writer) (int, error) { return 0, nil })
	e := aptEnv(t)
	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "dpkg-query" {
			return []byte(installed), nil
		}
		return []byte(dryRun), nil
	}
	return j, e
}

func TestPreviewOfAnUpgradeSplitsWhatElseChangesIntoInstalledAndNew(t *testing.T) {
	j, e := previewJobs(t, "openssl\t3.0\tarm64\tii \nlibssl3\t3.0\tarm64\tii \n",
		"Inst openssl [3.1] (3.0 repo [arm64])\nInst libssl3 [3.1] (3.0 repo [arm64])\nInst libnew1 (1.0 repo [arm64])\nConf openssl (3.0 repo [arm64])\n")
	res, err := j.preview(context.Background(), e, "upgrade_only", []string{"openssl"})
	require.NoError(t, err)
	assert.Empty(t, res.Refused)
	assert.Equal(t, []string{"libssl3"}, res.AlsoChanges, "installed: a restore point can put it back")
	assert.Equal(t, []string{"libnew1"}, res.AlsoInstalls, "new: a restore point cannot take it away")

	// naming the pulled-in package too leaves only the new one
	res, err = j.preview(context.Background(), e, "upgrade_only", []string{"openssl", "libssl3"})
	require.NoError(t, err)
	assert.Empty(t, res.AlsoChanges)
	assert.Equal(t, []string{"libnew1"}, res.AlsoInstalls)
}

func TestPreviewOfAnUpgradeRefusesWhatItCannotPutBackOrRead(t *testing.T) {
	j, e := previewJobs(t, "openssl\t3.0\tarm64\tii \n", "Inst openssl [3.1] (3.0 repo [arm64])\nRemv libold [1.0]\n")
	res, err := j.preview(context.Background(), e, "upgrade_only", []string{"openssl"})
	require.NoError(t, err)
	assert.Contains(t, res.Refused, "would remove libold")

	e.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Skipping typo, it is not installed and only upgrades are requested.\n"), nil
	}
	res, err = j.preview(context.Background(), e, "upgrade_only", []string{"typo"})
	require.NoError(t, err)
	assert.Contains(t, res.Refused, "typo is not installed")
}
