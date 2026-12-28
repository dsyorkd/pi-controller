package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type statFields struct{ ppid, utime, stime, threads, start, rss int }

func statLine(pid int, name, state string, f statFields) string {
	// pid (name) state ppid pgrp session tty tpgid flags minflt cminflt majflt cmajflt utime stime cutime cstime priority nice threads itrealvalue starttime vsize rss
	return fmt.Sprintf("%d (%s) %s %d 1 1 0 -1 0 0 0 0 0 %d %d 0 0 20 0 %d 0 %d 1000000 %d 18446744073709551615 0 0\n", pid, name, state, f.ppid, f.utime, f.stime, f.threads, f.start, f.rss)
}

func procNode(t *testing.T) sysEnv {
	t.Helper()
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\npi:x:1000:1000:Pi:/home/pi:/bin/bash\n")
	add := func(pid int, stat, uid, cmd string) {
		writeFile(t, e.fs.root, fmt.Sprintf("proc/%d/stat", pid), stat)
		writeFile(t, e.fs.root, fmt.Sprintf("proc/%d/status", pid), "Name:\tx\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n")
		writeFile(t, e.fs.root, fmt.Sprintf("proc/%d/cmdline", pid), cmd)
	}
	add(1, statLine(1, "systemd", "S", statFields{ppid: 0, utime: 10, stime: 5, threads: 1, start: 1, rss: 2000}), "0", "/sbin/init\x00splash\x00")
	add(2, statLine(2, "a b) c", "R", statFields{ppid: 1, utime: 100, stime: 50, threads: 4, start: 9, rss: 9000}), "1000", "mysql\x00--password\x00hunter2\x00--user=root\x00token=abc\x00DB_PASSWORD=x\x00")
	add(3, statLine(3, "evil\nname\u202e", "S", statFields{ppid: 1, utime: 0, stime: 0, threads: 1, start: 9, rss: 5}), "4242", "x\ny\x00\u202ez\x00"+strings.Repeat("A", 2000))
	writeFile(t, e.fs.root, "proc/self/stat", "not a process")
	writeFile(t, e.fs.root, "proc/cpuinfo", "x")
	return e
}

func TestProcessesAreListedBusiestFirstWithTheirOwnersAndTimes(t *testing.T) {
	r := collectProcesses(context.Background(), procNode(t))
	require.True(t, r.Known)
	assert.EqualValues(t, 3, r.Total)
	require.Len(t, r.Processes, 3)
	p := r.Processes[0]
	assert.EqualValues(t, 2, p.Pid, "most memory first")
	assert.Equal(t, "pi", p.User)
	assert.Equal(t, "a b) c", p.Name, "a name with spaces and a parenthesis is read whole")
	assert.EqualValues(t, 150, p.CpuTicks)
	assert.EqualValues(t, 4, p.Threads)
	assert.Equal(t, "R", p.State)
	assert.Equal(t, "root", r.Processes[1].User)
	assert.Equal(t, "4242", r.Processes[2].User, "an owner with no name shows its number")
}

func TestSecretsOnACommandLineAreHidden(t *testing.T) {
	r := collectProcesses(context.Background(), procNode(t))
	c := r.Processes[0].Cmdline
	assert.NotContains(t, c, "hunter2")
	assert.NotContains(t, c, "abc")
	assert.NotContains(t, c, "DB_PASSWORD=x")
	assert.Contains(t, c, "--password ***")
	assert.Contains(t, c, "--user=root", "an argument that is not a secret is kept")
	assert.Equal(t, []string{"a", "--token", "***", "b"}, hideSecrets([]string{"a", "--token", "xyz", "b"}))
	assert.Equal(t, []string{"a", "--keep", "b"}, hideSecrets([]string{"a", "--keep", "b"}))
}

func TestHostileNamesAndCommandLinesAreCleanedAndClipped(t *testing.T) {
	r := collectProcesses(context.Background(), procNode(t))
	var evil string
	var cmd string
	for _, p := range r.Processes {
		if p.Pid == 3 {
			evil, cmd = p.Name, p.Cmdline
		}
	}
	assert.Equal(t, "evil name", evil)
	assert.LessOrEqual(t, len([]rune(cmd)), 256)
	assert.True(t, strings.HasPrefix(cmd, "x y z"), cmd)
	for _, c := range cmd + evil {
		assert.False(t, unicode.IsControl(c) || unicode.Is(unicode.Cf, c), "%q", c)
	}
}

func TestANodeWithoutProcCannotBeListed(t *testing.T) {
	r := collectProcesses(context.Background(), fakeEnv(t, nil, nil))
	assert.False(t, r.Known)
	assert.NotEmpty(t, r.Warnings)
}

func TestTheRealProcIsReadable(t *testing.T) {
	if !pathExists(procDir) {
		t.Skip("no /proc")
	}
	r := collectProcesses(context.Background(), realSysEnv())
	require.True(t, r.Known)
	require.NotEmpty(t, r.Processes)
	for _, p := range r.Processes {
		assert.Positive(t, p.Pid)
		assert.NotEmpty(t, p.Name, "pid %d", p.Pid)
	}
}

func TestMoreSecretShapesAreHiddenAndAnUnknownShapePassesThrough(t *testing.T) {
	cases := map[string]string{
		"curl https://bob:hunter2@example.org/x":    "hunter2",
		"curl -H Authorization: Bearer abc123def":   "abc123def",
		"curl -H Authorization: Basic dXNlcjpwdw==": "dXNlcjpwdw==",
		"tool --auth-header=x Bearer topsecret":     "topsecret",
		"curl -u admin:s3cret https://example.org":  "s3cret",
		"mysql -uroot -pSECRETPW db":                "SECRETPW",
		"psql postgres://app:pa55@db/app":           "pa55",
	}
	for cmd, secret := range cases {
		args := strings.Split(cmd, " ")
		got := cleanedCmd(args)
		assert.NotContains(t, got, secret, cmd)
	}
	// Not every shape is known: a secret in a form the rules do not know is shown. This test documents that the
	// hiding is only for common shapes, so nobody takes it for a guarantee.
	assert.Contains(t, cleanedCmd([]string{"app", "--connect", "user/plainpw@db"}), "plainpw")
	assert.Contains(t, cleanedCmd([]string{"mysql", "-uroot", "-h", "db"}), "-uroot", "-u with the name stuck to it is not a secret")
}

func TestAProcessWhoseOwnerCannotBeReadIsNotShownAsRoot(t *testing.T) {
	e := procNode(t)
	require.NoError(t, os.Remove(e.fs.path("proc/2/status")))
	r := collectProcesses(context.Background(), e)
	for _, p := range r.Processes {
		if p.Pid == 2 {
			assert.Equal(t, "unknown", p.User)
		}
	}
}

func TestANodeWithMoreProcessesThanTheLimitSaysSoAndReadsTheLowestPidsFirst(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
	n := maxProcsRead + 50
	for pid := 1; pid <= n; pid++ {
		writeFile(t, e.fs.root, fmt.Sprintf("proc/%d/stat", pid), statLine(pid, "p", "S", statFields{ppid: 1, utime: 0, stime: 0, threads: 1, start: 1, rss: 10}))
	}
	r := collectProcesses(context.Background(), e)
	assert.EqualValues(t, n, r.Total)
	assert.EqualValues(t, maxProcsRead, r.Read)
	assert.True(t, r.Incomplete)
	assert.True(t, r.Truncated)
	assert.Len(t, r.Processes, maxProcsShown)
	assert.Contains(t, strings.Join(r.Warnings, " "), "lowest pids first")
	for _, p := range r.Processes {
		assert.LessOrEqual(t, p.Pid, int64(maxProcsRead), "pid 4001 and up were not read")
	}
}

func TestAnEndedRequestStopsTheScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := collectProcesses(ctx, procNode(t))
	assert.True(t, r.Incomplete)
	assert.Empty(t, r.Processes)
}
