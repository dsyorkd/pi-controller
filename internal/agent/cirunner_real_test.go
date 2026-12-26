package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const realJobWorkflow = `name: ci
on: [push]
# The job image is alpine, which has sh and no bash (the default shell of a step).
defaults:
  run:
    shell: sh
jobs:
  reach:
    runs-on: pi-ci
    steps:
      - run: echo "hello from a job as uid $(id -u)"
      - name: the Git server can be reached
        run: wget -q -T 6 -O /dev/null "$GIT_URL/api/healthz"
        env:
          GIT_URL: __GIT_URL__
  private:
    runs-on: pi-ci
    steps:
      - name: a private address on the node is refused
        run: |
          if wget -q -T 5 -O /dev/null 10.99.0.1:8000/; then echo "reached a private address"; exit 1; fi
          echo "refused, as it must be"
`

// A real job on a real Git server, run by the real runner: a throwaway machine such as a CI runner. Needs root, Docker,
// Podman, nftables, systemd and git. Set PI_CI_REAL_JOB=1 and PI_CI_EXE to a built pi-agent. Nothing runs without both.
// It turns build jobs on through the agent, pushes a workflow to a real Gitea, and waits for the two jobs to pass: one
// reaches the Git server, one is refused a private address on the node.
func TestRealCIJob(t *testing.T) {
	exe := os.Getenv("PI_CI_EXE")
	if os.Getenv("PI_CI_REAL_JOB") != "1" || exe == "" || os.Geteuid() != 0 {
		t.Skip("set PI_CI_REAL_JOB=1 and PI_CI_EXE=<pi-agent>, and run as root on a machine you can throw away")
	}
	ctx := context.Background()
	sh := func(cmd string) (string, error) {
		out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	node := primaryAddress()
	require.NotEmpty(t, node)
	t.Logf("this node's address: %s, architecture %s", node, runtime.GOARCH)

	// A private address with something listening on it: a job that could reach it would be reaching the node.
	_, _ = sh("ip addr add 10.99.0.1/32 dev lo")
	_, _ = sh("(python3 -m http.server 8000 --bind 10.99.0.1 >/dev/null 2>&1 &)")
	time.Sleep(time.Second)
	out, err := sh("curl -s -m 4 -o /dev/null -w '%{http_code}' 10.99.0.1:8000/")
	require.NoError(t, err, out)
	require.Equal(t, "200", out, "control: the private listener answers")
	t.Cleanup(func() { _, _ = sh("pkill -f 'http.server 8000 --bind 10.99.0.1'; ip addr del 10.99.0.1/32 dev lo") })

	// The Git server, with CI on, over a Docker image from whichever registry will give it.
	spec := appCatalog["gitea"]
	oldImage := spec.image
	t.Cleanup(func() { spec.image = oldImage; _ = exec.Command("docker", "rm", "-f", "gitea").Run() })
	digest := strings.SplitN(giteaImage, "@", 2)[1]
	spec.image = pullDockerFromAny(t, []string{"docker.io/gitea/gitea", "mirror.gcr.io/gitea/gitea"}, digest)

	m := NewAppManager(newTestApps(t, &fakeRunner{}).logger)
	m.dataDir = filepath.Join(t.TempDir(), "apps")
	m.timeout = 8 * time.Minute
	m.setupPoll = 2 * time.Second
	pass := "Real-job-pass-12345"
	web := "13030"
	require.NoError(t, m.Deploy(&pb.DeployAppRequest{App: "gitea", Settings: map[string]string{"web_port": web, "ssh_port": "12222", "bind_address": node, "admin_password": pass, "actions": "true", "site_url": "http://" + node + ":" + web + "/"}}))
	m.Wait()
	st, err := m.Status(ctx, "gitea")
	require.NoError(t, err)
	require.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase, st.Message)
	gitURL := "http://" + node + ":" + web

	call := func(method, path, body string) (int, []byte) {
		req, err := http.NewRequest(method, gitURL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.SetBasicAuth("owner", pass)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	var token string
	var seen []string
	for try := 0; try < 15 && token == ""; try++ {
		seen = seen[:0]
		for _, try := range []struct{ method, path string }{
			{"POST", "/api/v1/admin/actions/runners/registration-token"},
			{"GET", "/api/v1/admin/actions/runners/registration-token"},
			{"POST", "/api/v1/admin/runners/registration-token"},
			{"GET", "/api/v1/admin/runners/registration-token"},
			{"POST", "/api/v1/user/actions/runners/registration-token"},
			{"GET", "/api/v1/user/actions/runners/registration-token"},
		} {
			code, b := call(try.method, try.path, "")
			if code != 200 && code != 201 {
				seen = append(seen, fmt.Sprintf("%s %s: %d %.120s", try.method, try.path, code, b))
				continue
			}
			var r struct {
				Token string `json:"token"`
			}
			require.NoError(t, json.Unmarshal(b, &r))
			token = r.Token
			break
		}
		if token == "" {
			time.Sleep(2 * time.Second)
		}
	}
	require.NotEmpty(t, token, "the Git server gave no runner registration token: %v", seen)

	// Turn build jobs on through the agent: the real guard, the real runner image, the real sign-in. The pull goes
	// through the same retries as the checks that prove the runner, because the registries turn CI runners away now and then.
	c := NewCIRunnerForThisNode()
	c.g.exe = exe
	c.g.r = sayingRunner{t: t, url: gitURL, inner: c.g.r}
	c.r = sayingRunner{t: t, url: gitURL, inner: c.r}
	label := "pi-ci:docker://public.ecr.aws/docker/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	t.Cleanup(func() {
		_ = c.Disable(ctx)
		_, _ = sh("loginctl disable-linger pi-ci; userdel -r pi-ci")
	})
	var enableErr error
	for try := 1; try <= 4; try++ {
		if enableErr = c.Enable(ctx, CIRunnerParams{GitURL: gitURL, Token: token, Name: "ci-test", Labels: []string{label}}); enableErr == nil || !strings.Contains(enableErr.Error(), "could not pull") {
			break
		}
		t.Logf("turning jobs on, try %d: %v", try, enableErr)
		time.Sleep(time.Duration(try*20) * time.Second)
	}
	if enableErr != nil {
		// Say what the job user itself sees, since the sign-in error is cut short.
		for _, cmd := range []string{
			"nft list table inet pi_ci",
			"setpriv --reuid pi-ci --regid pi-ci --init-groups curl -sS -m 5 -o /dev/null -w 'job user to Git server: %{http_code}' " + gitURL + "/api/v1/version",
			"setpriv --reuid pi-ci --regid pi-ci --init-groups curl -sS -m 5 -o /dev/null -w 'job user to node address, other port: %{http_code}' http://" + node + ":22/",
			"ip -4 addr",
		} {
			diag, derr := sh(cmd + " 2>&1")
			t.Logf("$ %s\n%s (%v)", cmd, diag, derr)
		}
	}
	require.NoError(t, enableErr)
	status := c.Status(ctx)
	require.True(t, status.Enabled, "%+v", status)
	require.Empty(t, status.GuardError)
	t.Logf("status: %+v", status)
	if out, _ := sh("systemctl is-active pi-ci-podman.service"); !strings.Contains(out, "active") || strings.Contains(out, "inactive") {
		by, _ := sh("id -u pi-ci")
		hand, _ := sh("timeout 10 setpriv --reuid pi-ci --regid pi-ci --init-groups env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/var/lib/pi-ci XDG_RUNTIME_DIR=/run/user/" + by + " sh -c 'cd \"$HOME\" && exec /usr/bin/podman --log-level=debug system service --time=2 unix:///run/user/" + by + "/podman/by-hand.sock' 2>&1 | tail -25; systemctl cat pi-ci-podman.service | head -20")
		t.Logf("the Podman socket unit is not active; by hand it says:\n%s", hand)
	}
	// Fail now, with the words above, rather than after the long wait for jobs that cannot start.
	state, _ := sh("systemctl is-active pi-ci-podman.service")
	require.Equal(t, "active", state, "the Podman socket unit of the runner is not running")
	dump := func() {
		// The runner restarts in a loop while the Podman socket is missing, so the first words of each unit say more than
		// the last lines do.
		out, _ := sh("journalctl -u pi-ci-podman.service -o cat --no-pager | grep -v -e '^Started' -e '^Stopped' -e '^pi-ci-podman.service' | sort | uniq -c | sort -rn | head -15")
		t.Logf("what the Podman socket unit said:\n%s", out)
		out, _ = sh("journalctl -u pi-ci-runner.service -o cat --no-pager | grep -v -e '^Started' -e '^Stopped' -e '^Starting' -e '^pi-ci-runner.service' | sort | uniq -c | sort -rn | head -15")
		t.Logf("what the runner said:\n%s", out)
		out, _ = sh("systemctl show pi-ci-podman.service -p ExecMainStatus -p Result -p NRestarts; ls -la /run/user/$(id -u pi-ci) 2>&1 | head; loginctl list-users 2>&1")
		t.Logf("socket unit state:\n%s", out)
		// What the jobs themselves printed, from the Git server's own log files (compressed once a job is over).
		out, _ = sh("docker exec gitea sh -c 'find / -path /proc -prune -o -path \"*actions_log*\" -type f -print 2>/dev/null'")
		t.Logf("job log files on the Git server:\n%s", out)
		for _, f := range strings.Fields(out) {
			text, _ := sh("docker cp gitea:" + f + " /tmp/job.log.cp && (zstd -dc /tmp/job.log.cp 2>/dev/null || cat /tmp/job.log.cp) | tail -60")
			t.Logf("job log %s:\n%s", f, text)
		}
	}

	// A repository with the workflow in it. The push that adds it starts the jobs.
	code, b := call("POST", "/api/v1/user/repos", `{"name":"ci-demo","auto_init":true,"private":true}`)
	require.Equal(t, 201, code, string(b))
	wf := strings.ReplaceAll(realJobWorkflow, "__GIT_URL__", gitURL)
	body, _ := json.Marshal(map[string]string{"message": "add the workflow", "content": base64.StdEncoding.EncodeToString([]byte(wf))})
	code, b = call("POST", "/api/v1/repos/owner/ci-demo/contents/.gitea/workflows/ci.yaml", string(body))
	require.Equal(t, 201, code, string(b))

	// Wait for both jobs. Anything but success is a failure of the whole feature, with the runner's log to read.
	deadline := time.Now().Add(10 * time.Minute)
	var last string
	for time.Now().Before(deadline) {
		code, b = call("GET", "/api/v1/repos/owner/ci-demo/actions/tasks", "")
		if code == 200 {
			var r struct {
				Runs []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"workflow_runs"`
			}
			require.NoError(t, json.Unmarshal(b, &r))
			last = string(b)
			done, ok := 0, 0
			for _, run := range r.Runs {
				switch run.Status {
				case "success":
					done++
					ok++
				case "failure", "cancelled", "skipped":
					done++
				}
			}
			if done >= 2 {
				if ok < 2 {
					dump()
				}
				assert.GreaterOrEqual(t, ok, 2, "both jobs should pass: %s", last)
				return
			}
		}
		time.Sleep(10 * time.Second)
	}
	dump()
	require.Fail(t, fmt.Sprintf("the jobs did not finish in time; last answer: %s", last))
}

// pullDockerFromAny pulls the same digest from each registry in turn, with a few rounds and pauses, and returns the
// reference that worked.
func pullDockerFromAny(t *testing.T, sources []string, digest string) string {
	t.Helper()
	for round := 1; round <= 4; round++ {
		for _, src := range sources {
			ref := src + "@" + digest
			if out, err := exec.Command("docker", "pull", "-q", ref).CombinedOutput(); err == nil {
				return ref
			} else {
				t.Logf("docker pull %s: %s", ref, oneLine(out))
			}
		}
		time.Sleep(time.Duration(round*15) * time.Second)
	}
	require.FailNow(t, "the image could not be pulled from any registry")
	return ""
}

// sayingRunner passes every command on and tells the test the whole of what a sign-in said, because the product
// keeps only the start of a failed command's output.
type sayingRunner struct {
	t     *testing.T
	url   string
	inner CommandRunner
}

func (s sayingRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if strings.Contains(strings.Join(args, " "), " register ") {
		// The guard is on and the sign-in is about to start: say what the job user's network sees right now.
		for _, cmd := range []string{
			"nft list table inet pi_ci",
			"iptables -t nat -S | grep -e 13030 -e DOCKER",
			"setpriv --reuid pi-ci --regid pi-ci --init-groups curl -sS -m 6 -o /dev/null -w 'job user to Git server: %{http_code}' " + s.url + "/api/v1/version",
			"setpriv --reuid pi-ci --regid pi-ci --init-groups curl -sS -m 6 -o /dev/null -w 'job user to Git server container: %{http_code}' http://$(docker inspect -f '{{.NetworkSettings.IPAddress}}' gitea):3000/api/v1/version",
		} {
			diag, derr := exec.Command("sh", "-c", cmd+" 2>&1").CombinedOutput()
			s.t.Logf("before the sign-in $ %s\n%s (%v)", cmd, diag, derr)
		}
	}
	out, err := s.inner.Run(ctx, env, name, args...)
	if strings.Contains(strings.Join(args, " "), " register ") && err != nil {
		tail := string(out)
		if len(tail) > 3000 {
			tail = tail[len(tail)-3000:]
		}
		s.t.Logf("the sign-in said (end of its output): %s", tail)
	}
	return out, err
}
