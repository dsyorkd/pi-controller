package agent

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckPackageJob(t *testing.T) {
	assert.NoError(t, checkPackageJob("install", []string{"nginx", "libssl3", "g++", "python3.11", "foo:amd64"}))
	assert.NoError(t, checkPackageJob("refresh", nil))
	assert.NoError(t, checkPackageJob("upgrade_all", nil))
	for _, bad := range [][]string{nil, {"-y"}, {"--allow-remove-essential"}, {"a b"}, {"a;rm"}, {"$(id)"}, {"../x"}, {""}, {"a\nb"}} {
		assert.Equal(t, codes.InvalidArgument, status.Code(checkPackageJob("install", bad)), bad)
	}
	assert.Equal(t, codes.InvalidArgument, status.Code(checkPackageJob("refresh", []string{"x"})))
	assert.Equal(t, codes.InvalidArgument, status.Code(checkPackageJob("purge", []string{"x"})))
	many := make([]string, 21)
	for i := range many {
		many[i] = "pkg"
	}
	assert.Equal(t, codes.InvalidArgument, status.Code(checkPackageJob("install", many)))
	for _, p := range []string{"openssh-server", "systemd", "sudo", "network-manager", "apt"} {
		assert.Equal(t, codes.FailedPrecondition, status.Code(checkPackageJob("remove", []string{"htop", p})), p)
		assert.NoError(t, checkPackageJob("install", []string{p}), "installing a protected package is fine")
	}
}

func TestPkgCommandPerManager(t *testing.T) {
	cases := map[string][]string{
		"apt":    {"apt-get", "install", "-y", "-o", "Dpkg::Options::=--force-confold", "htop"},
		"dnf":    {"dnf", "-y", "install", "htop"},
		"apk":    {"apk", "add", "htop"},
		"pacman": {"pacman", "-S", "--noconfirm", "--needed", "htop"},
		"zypper": {"zypper", "--non-interactive", "install", "htop"},
	}
	for mgr, want := range cases {
		got, err := pkgCommand(mgr, "install", []string{"htop"})
		require.NoError(t, err)
		assert.Equal(t, want, got, mgr)
	}
	_, err := pkgCommand("pacman", "refresh", nil)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "never refresh pacman without upgrading")
	_, err = pkgCommand("", "install", []string{"x"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func waitState(t *testing.T, j *packageJobs, id string) string {
	t.Helper()
	require.Eventually(t, func() bool { s, _ := j.get(id, 0); return s != nil && s.State != "running" }, 2*time.Second, 5*time.Millisecond)
	s, _ := j.get(id, 0)
	return s.State
}

func TestPackageJobRunsAndPagesItsOutput(t *testing.T) {
	var got []string
	j := &packageJobs{exec: func(_ context.Context, argv []string, out io.Writer) (int, error) {
		got = argv
		_, _ = out.Write([]byte("Reading package lists...\r\nSetting up htop\npartial"))
		return 0, nil
	}}
	e := fakeEnv(t, []string{"apt-get"}, nil)
	id, err := j.start(e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", waitState(t, j, id))
	assert.Equal(t, []string{"apt-get", "install", "-y", "-o", "Dpkg::Options::=--force-confold", "htop"}, got)

	s, err := j.get("", 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"$ apt-get install -y -o Dpkg::Options::=--force-confold htop", "Reading package lists...", "Setting up htop", "partial"}, s.Lines)
	assert.Equal(t, int32(4), s.NextLine)
	rest, _ := j.get(id, 2)
	assert.Equal(t, []string{"Setting up htop", "partial"}, rest.Lines)
	_, err = j.get("nope", 0)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestPackageJobFailureAndOneAtATime(t *testing.T) {
	release := make(chan struct{})
	j := &packageJobs{exec: func(_ context.Context, argv []string, out io.Writer) (int, error) {
		<-release
		_, _ = out.Write([]byte("E: Unable to locate package nosuch\n"))
		return 100, nil
	}}
	e := fakeEnv(t, []string{"apt-get"}, nil)
	id, err := j.start(e, "install", []string{"nosuch"}, false)
	require.NoError(t, err)
	_, err = j.start(e, "refresh", nil, false)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a second job is refused while one runs")
	close(release)
	assert.Equal(t, "failed", waitState(t, j, id))
	s, _ := j.get(id, 0)
	assert.Equal(t, int32(100), s.ExitCode)
	assert.Contains(t, s.Error, "100")
	_, err = j.start(e, "refresh", nil, false)
	assert.NoError(t, err, "a finished job does not block the next")
}

func TestUpgradeAllNeedsConfirmationOnANetbootNode(t *testing.T) {
	j := &packageJobs{exec: func(context.Context, []string, io.Writer) (int, error) { return 0, nil }}
	e := fakeEnv(t, []string{"apt-get"}, nil)
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.9:/pi / nfs rw 0 0\n")
	_, err := j.start(e, "upgrade_all", nil, false)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "boots from the network")
	id, err := j.start(e, "upgrade_all", nil, true)
	require.NoError(t, err)
	waitState(t, j, id)
	// Installing one package is not held back.
	id, err = j.start(e, "install", []string{"htop"}, false)
	require.NoError(t, err)
	waitState(t, j, id)
}

func TestJobOutputIsCapped(t *testing.T) {
	j := &packageJobs{exec: func(_ context.Context, _ []string, out io.Writer) (int, error) {
		_, _ = out.Write([]byte(strings.Repeat("x\n", maxJobLines+50)))
		_, _ = out.Write([]byte(strings.Repeat("y", maxLineLength*2) + "\n"))
		return 0, nil
	}}
	id, err := j.start(fakeEnv(t, []string{"apk"}, nil), "refresh", nil, false)
	require.NoError(t, err)
	waitState(t, j, id)
	s, _ := j.get(id, 0)
	assert.Len(t, s.Lines, maxJobLines)
	assert.Greater(t, s.NextLine, int32(maxJobLines), "line numbers keep counting after old lines are dropped")
	assert.LessOrEqual(t, len(s.Lines[len(s.Lines)-1]), maxLineLength+len("…"))
}

func TestRealJobExecReportsExitCodesAndStopsTheWholeGroup(t *testing.T) {
	var sb strings.Builder
	code, err := realJobExec(context.Background(), []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, &sb)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Contains(t, sb.String(), "out")
	assert.Contains(t, sb.String(), "err")

	_, err = realJobExec(context.Background(), []string{"/nonexistent-binary"}, io.Discard)
	assert.Error(t, err)

	// A command that starts a child and sleeps is stopped with its child when the context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _ = realJobExec(ctx, []string{"sh", "-c", "sleep 30 & wait"}, io.Discard)
	assert.Less(t, time.Since(start), 10*time.Second)
}
