package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRunnerBytes = "pretend this is the runner"
	testToken       = "sample-value-for-tests"
)

// runnerNode is a node that can also unpack the runner image and register the runner.
type runnerNode struct {
	*ciNode
	content     string // what the runner file inside the image holds
	failCreate  bool
	failSignIn  bool
	active      string                  // what `systemctl is-active` answers for the runner
	tokenInArgs bool                    // set when any command line carried the token
	tokenFile   string                  // what the file the sign-in reads its token line from held
	plant       func(dest string) error // when set, what `podman cp` leaves at the destination instead of the runner
}

func (n *runnerNode) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	if strings.Contains(line, testToken) {
		n.tokenInArgs = true
	}
	switch {
	case name == "setpriv" && strings.Contains(line, " podman create "):
		_, _ = n.ciNode.Run(ctx, env, name, args...)
		if n.failCreate {
			return []byte("Error: no space left on device"), errors.New("exit status 125")
		}
		return []byte("c0ffee\n"), nil
	case name == "setpriv" && strings.Contains(line, " podman cp "):
		_, _ = n.ciNode.Run(ctx, env, name, args...)
		if n.plant != nil {
			return nil, n.plant(args[len(args)-1])
		}
		return nil, os.WriteFile(args[len(args)-1], []byte(n.content), 0o644)
	case name == "setpriv" && strings.Contains(line, " register "):
		_, _ = n.ciNode.Run(ctx, env, name, args...)
		b, _ := os.ReadFile(args[len(args)-1])
		n.tokenFile = string(b)
		if n.failSignIn {
			return []byte("Error: invalid token " + testToken), errors.New("exit status 1")
		}
		return nil, nil
	case name == "systemctl" && len(args) == 2 && args[0] == "is-active":
		return []byte(n.active + "\n"), nil
	}
	return n.ciNode.Run(ctx, env, name, args...)
}

func newTestRunner(t *testing.T) (*CIRunner, *runnerNode) {
	t.Helper()
	n := &runnerNode{ciNode: healthyNode(), content: testRunnerBytes, active: "active"}
	g := newCIGuard(t, n.ciNode)
	g.r = n
	root := t.TempDir()
	sum := sha256.Sum256([]byte(testRunnerBytes))
	c := &CIRunner{
		g: g, r: n, arch: "arm64", sums: map[string]string{"arm64": hex.EncodeToString(sum[:])}, image: "example.test/runner@sha256:abc", srcBin: "/usr/local/bin/act_runner",
		p: ciRunnerPaths{binary: filepath.Join(root, "lib", "act_runner"), workdir: filepath.Join(root, "var"), config: filepath.Join(root, "lib", "runner.yaml"), home: "/home/pi-ci"},
		lookup: func(host string) ([]netip.Addr, error) {
			switch host {
			case "git.lan":
				return []netip.Addr{netip.MustParseAddr("192.168.1.5")}, nil
			case "two.lan":
				return []netip.Addr{netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("192.168.1.6")}, nil
			case "v6.lan":
				return []netip.Addr{netip.MustParseAddr("fd00::5")}, nil
			}
			return nil, errors.New("no such host")
		},
	}
	return c, n
}

func goodParams() CIRunnerParams {
	return CIRunnerParams{GitURL: "http://192.168.1.5:3030", Token: testToken, Name: "pi-ci-1"}
}

func TestCIRunnerEnableInstallsRegistersAndStartsItBehindTheGuard(t *testing.T) {
	c, n := newTestRunner(t)
	require.NoError(t, c.Enable(context.Background(), goodParams()))

	b, err := os.ReadFile(c.p.binary)
	require.NoError(t, err)
	assert.Equal(t, testRunnerBytes, string(b))
	st, err := os.Stat(c.p.binary)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), st.Mode().Perm())

	cfg, err := os.ReadFile(c.p.config)
	require.NoError(t, err)
	for _, want := range []string{"capacity: 1", "enabled: false", "privileged: false", "--cap-drop ALL", "--read-only", "--memory 2g", ciDefaultLabel} {
		assert.Contains(t, string(cfg), want)
	}
	assert.Contains(t, string(cfg), `docker_host: "-"`, "the runner finds the host itself, and mounts no socket into jobs")
	assert.NotContains(t, string(cfg), "podman.sock", "no job container is handed the Podman socket")

	assert.True(t, n.ran(`setpriv --reuid pi-ci --regid pi-ci --init-groups env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/home/pi-ci USER=pi-ci XDG_RUNTIME_DIR=/run/user/1500 sh -c cd "$HOME" && exec "$@" sh podman pull`), "commands run from the job user's home, in a clean environment")
	assert.False(t, n.tokenInArgs, "the token is never on a command line")
	assert.Equal(t, testToken+"\n", n.tokenFile, "the sign-in reads the token as one line from its input, because act_runner takes it nowhere else")
	_, err = os.Stat(filepath.Join(c.p.workdir, ".register-token"))
	assert.True(t, os.IsNotExist(err), "the token file is removed")

	unit, err := os.ReadFile(filepath.Join(c.g.p.systemd, ciRunnerUnit))
	require.NoError(t, err)
	for _, want := range []string{"ExecStartPre=+/usr/local/bin/pi-agent ci-check\n", "Requires=" + ciRulesUnit, "After=" + ciRulesUnit, "User=pi-ci", "daemon --once", "Environment=DOCKER_HOST=unix:///run/user/1500/podman/podman.sock\n"} {
		assert.Contains(t, string(unit), want)
	}
	podman, err := os.ReadFile(filepath.Join(c.g.p.systemd, ciPodmanUnit))
	require.NoError(t, err)
	assert.Contains(t, string(podman), "Requires=user@1500.service "+ciRulesUnit, "the socket never exists without the rules")
	assert.Contains(t, string(podman), "ExecStartPre=/bin/mkdir -p /run/user/1500/podman\n", "Podman does not make the folder its socket goes in")
	assert.True(t, n.ran("systemctl enable --now "+ciRunnerUnit))

	status := c.Status(context.Background())
	assert.True(t, status.Enabled)
	assert.True(t, status.Running)
	assert.Equal(t, "pi-ci-1", status.Name)
	assert.Equal(t, "http://192.168.1.5:3030", status.GitURL)
	assert.Empty(t, status.GuardError)
	assert.NotEmpty(t, status.NameServers)
	raw, _ := marshalForTest(status)
	assert.NotContains(t, raw, testToken)
}

func TestCIRunnerRefusesACpuWithNoBuild(t *testing.T) {
	c, n := newTestRunner(t)
	c.arch = "arm"
	err := c.Enable(context.Background(), goodParams())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no build runner for this kind of CPU (arm)")
	assert.False(t, n.ran("useradd"), "nothing was changed")
	assert.Contains(t, strings.Join(c.Status(context.Background()).Problems, "\n"), "no build runner for this kind of CPU")
}

func TestCIRunnerWillNotInstallARunnerThatIsNotTheKnownBuild(t *testing.T) {
	c, n := newTestRunner(t)
	n.content = "something else"
	err := c.Enable(context.Background(), goodParams())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the build this agent knows")
	assertNothingLeft(t, c, n)
}

func assertNothingLeft(t *testing.T, c *CIRunner, n *runnerNode) {
	t.Helper()
	for _, f := range []string{c.p.binary, c.p.config, c.statePath(), filepath.Join(c.g.p.systemd, ciRunnerUnit), filepath.Join(c.g.p.systemd, ciPodmanUnit), filepath.Join(c.g.p.dir, ciExpectedFile), filepath.Join(c.p.workdir, ".register-token")} {
		_, err := os.Stat(f)
		assert.True(t, os.IsNotExist(err), "%s was left behind", f)
	}
	assert.Empty(t, n.listing, "the job network rules were taken off again")
	assert.False(t, c.Status(context.Background()).Enabled)
}

func TestCIRunnerTakesItselfOffWhenTheGitServerRefusesTheToken(t *testing.T) {
	c, n := newTestRunner(t)
	n.failSignIn = true
	err := c.Enable(context.Background(), goodParams())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the Git server did not accept the runner")
	assert.NotContains(t, err.Error(), testToken, "the token is hidden in what is reported")
	assertNothingLeft(t, c, n)
}

func TestCIRunnerTakesItselfOffWhenTheImageCannotBeUnpacked(t *testing.T) {
	c, n := newTestRunner(t)
	n.failCreate = true
	err := c.Enable(context.Background(), goodParams())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not unpack the runner image")
	assertNothingLeft(t, c, n)
}

func TestCIRunnerChecksWhatItIsGiven(t *testing.T) {
	for name, tc := range map[string]struct {
		mod  func(*CIRunnerParams)
		want string
	}{
		"short token":        {func(p *CIRunnerParams) { p.Token = "abc" }, "registration token"},
		"token with a quote": {func(p *CIRunnerParams) { p.Token = "abcdefgh'ijk" }, "registration token"},
		"bad name":           {func(p *CIRunnerParams) { p.Name = "a b" }, "runner's name"},
		"bad label":          {func(p *CIRunnerParams) { p.Labels = []string{"ubuntu:host"} }, "must look like name:docker://image"},
		"too many labels": {func(p *CIRunnerParams) {
			p.Labels = []string{"a:docker://x", "b:docker://x", "c:docker://x", "d:docker://x", "e:docker://x", "f:docker://x", "g:docker://x", "h:docker://x", "i:docker://x"}
		}, "at most 8 labels"},
		"not http":           {func(p *CIRunnerParams) { p.GitURL = "ftp://192.168.1.5" }, "must look like http://"},
		"credentials in url": {func(p *CIRunnerParams) { p.GitURL = "http://me:pw@192.168.1.5" }, "must look like http://"},
		"loopback":           {func(p *CIRunnerParams) { p.GitURL = "http://127.0.0.1:3000" }, "loopback"},
		"two addresses":      {func(p *CIRunnerParams) { p.GitURL = "http://two.lan" }, "exactly one IPv4 address, it has 2"},
		"only ipv6":          {func(p *CIRunnerParams) { p.GitURL = "http://v6.lan" }, "exactly one IPv4 address, it has 0"},
		"unknown host":       {func(p *CIRunnerParams) { p.GitURL = "http://nowhere.lan" }, "cannot look up"},
		"bad port":           {func(p *CIRunnerParams) { p.GitURL = "http://192.168.1.5:99999" }, "is not a port"},
	} {
		t.Run(name, func(t *testing.T) {
			c, n := newTestRunner(t)
			p := goodParams()
			tc.mod(&p)
			err := c.Enable(context.Background(), p)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.False(t, n.ran("useradd"), "a refused request changes nothing")
		})
	}
}

func TestCIRunnerFindsTheGitServerByNameAndDefaultPorts(t *testing.T) {
	c, _ := newTestRunner(t)
	addr, port, err := c.gitTarget("https://git.lan")
	require.NoError(t, err)
	assert.Equal(t, "192.168.1.5", addr)
	assert.Equal(t, 443, port)
	_, port, err = c.gitTarget("http://git.lan")
	require.NoError(t, err)
	assert.Equal(t, 80, port)
}

func TestCIRunnerIsOnlyTurnedOnOnce(t *testing.T) {
	c, _ := newTestRunner(t)
	require.NoError(t, c.Enable(context.Background(), goodParams()))
	err := c.Enable(context.Background(), goodParams())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already on")
}

func TestCIRunnerDisableRemovesEverythingButTheUser(t *testing.T) {
	c, n := newTestRunner(t)
	require.NoError(t, c.Enable(context.Background(), goodParams()))
	require.NoError(t, c.Disable(context.Background()))
	assertNothingLeft(t, c, n)
	assert.True(t, n.ran("systemctl disable --now "+ciRunnerUnit))
	assert.False(t, n.ran("userdel"), "the job user and its home stay")
}

func TestCIRunnerStatusShowsWhyTheGuardRefuses(t *testing.T) {
	c, n := newTestRunner(t)
	require.NoError(t, c.Enable(context.Background(), goodParams()))
	n.listing = ""
	n.active = "inactive"
	st := c.Status(context.Background())
	assert.True(t, st.Enabled)
	assert.False(t, st.Running)
	assert.Contains(t, st.GuardError, "the job network rules are missing")
}

func marshalForTest(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func TestCIRunnerRPCsAnswerWhatIsWrongWithTheRequestApartFromTheNode(t *testing.T) {
	c, _ := newTestRunner(t)
	old := ciRunnerFor
	ciRunnerFor = func() *CIRunner { return c }
	t.Cleanup(func() { ciRunnerFor = old })
	s := &AgentService{}
	ctx := context.Background()

	_, err := s.EnableCIRunner(ctx, &pb.EnableCIRunnerRequest{GitUrl: "ftp://x", Token: testToken})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "the request is wrong")

	c.arch = "arm"
	_, err = s.EnableCIRunner(ctx, &pb.EnableCIRunnerRequest{GitUrl: "http://192.168.1.5:3030", Token: testToken})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a CPU with no build is the node's doing, and is refused before anything is changed")
	c.arch = "arm64"

	got, err := s.EnableCIRunner(ctx, &pb.EnableCIRunnerRequest{GitUrl: "http://192.168.1.5:3030", Token: testToken, Name: "n1"})
	require.NoError(t, err)
	assert.True(t, got.Enabled)
	assert.Equal(t, "n1", got.Name)
	assert.NotContains(t, got.String(), testToken)

	_, err = s.EnableCIRunner(ctx, &pb.EnableCIRunnerRequest{GitUrl: "http://192.168.1.5:3030", Token: testToken})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "already on is a matter of the node")

	st, err := s.GetCIRunner(ctx, &pb.GetCIRunnerRequest{})
	require.NoError(t, err)
	assert.True(t, st.Enabled)

	off, err := s.DisableCIRunner(ctx, &pb.DisableCIRunnerRequest{})
	require.NoError(t, err)
	assert.False(t, off.Enabled)
}

func TestCIRunnerWarnsWhenTheGitServerIsPlainHttp(t *testing.T) {
	c, _ := newTestRunner(t)
	require.NoError(t, c.Enable(context.Background(), goodParams()))
	st := c.Status(context.Background())
	require.Len(t, st.Warnings, 1)
	assert.Contains(t, st.Warnings[0], "plain http")
	assert.Contains(t, st.Warnings[0], "unencrypted")

	c2, _ := newTestRunner(t)
	p := goodParams()
	p.GitURL = "https://192.168.1.5:3030"
	require.NoError(t, c2.Enable(context.Background(), p))
	assert.Empty(t, c2.Status(context.Background()).Warnings)
	assert.Equal(t, st.Warnings, ciStatusToProto(st).Warnings)
}

// A job can leave anything it likes in the job user's folder. Root must neither write through it nor read from it.
func TestCIRunnerIgnoresLinksAndPipesLeftWhereItWrites(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, []byte("not yours"), 0o644))
	for name, plant := range map[string]func(path string) error{
		"symlink": func(path string) error { return os.Symlink(outside, path) },
		"fifo":    func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run("token file "+name, func(t *testing.T) {
			c, _ := newTestRunner(t)
			require.NoError(t, os.MkdirAll(c.p.workdir, 0o755))
			require.NoError(t, plant(filepath.Join(c.p.workdir, ".register-token")))
			require.NoError(t, c.Enable(context.Background(), goodParams()), "what was planted is removed, not followed")
			got, err := os.ReadFile(outside)
			require.NoError(t, err)
			assert.Equal(t, "not yours", string(got), "nothing outside was written")
			_, err = os.Lstat(filepath.Join(c.p.workdir, ".register-token"))
			assert.True(t, os.IsNotExist(err))
		})
		t.Run("copied runner "+name, func(t *testing.T) {
			c, n := newTestRunner(t)
			n.plant = func(dest string) error { _ = os.Remove(dest); return plant(dest) }
			err := c.Enable(context.Background(), goodParams())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "the copied runner cannot be used")
			got, rerr := os.ReadFile(outside)
			require.NoError(t, rerr)
			assert.Equal(t, "not yours", string(got))
			assertNothingLeft(t, c, n)
		})
	}
	t.Run("copied runner too large", func(t *testing.T) {
		c, n := newTestRunner(t)
		n.plant = func(dest string) error {
			f, err := os.Create(dest)
			if err != nil {
				return err
			}
			defer f.Close()
			return f.Truncate(ciRunnerMaxSize + 1)
		}
		err := c.Enable(context.Background(), goodParams())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "larger than")
		assertNothingLeft(t, c, n)
	})
}

func TestCIRunnerTwoTurnOnsAtOnceGiveOneSuccessAndOneAlreadyOn(t *testing.T) {
	c, _ := newTestRunner(t)
	old := ciRunnerFor
	ciRunnerFor = func() *CIRunner { return c }
	t.Cleanup(func() { ciRunnerFor = old })
	s := &AgentService{}
	req := &pb.EnableCIRunnerRequest{GitUrl: "http://192.168.1.5:3030", Token: testToken}

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.EnableCIRunner(context.Background(), req)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	var ok, refused int
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "already on"):
			refused++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	assert.Equal(t, 1, ok)
	assert.Equal(t, 1, refused)
}
