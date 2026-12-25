package agentcmd

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// The config `pi install-server` writes, and nothing else, must give a node
// whose UI answers over HTTPS with no file made by hand. This runs the real
// binary on that config (only the directories and ports are changed, so the test
// can run anywhere), because a server that stops at start-up cannot be seen by
// a test that only reads the config.
func TestServerStartedWithTheInstalledConfigServesHTTPS(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	repo := filepath.Join(filepath.Dir(thisFile), "..", "..", "..")
	work := t.TempDir()
	bin := filepath.Join(work, "pi")
	build := exec.Command("go", "build", "-o", bin, "./cmd/pi")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the binary: %v\n%s", err, out)
	}

	var ran []string
	s := fakeServerSystem(t, work, &ran)
	require.NoError(t, writeServerConfig(s))
	raw, err := os.ReadFile(s.path(installedConfig))
	require.NoError(t, err)

	// The ports are probed and then released, so another test binary can take one before the server binds it.
	// That is a clash in the test, not in the server: try again with new ports a few times.
	for attempt := 1; ; attempt++ {
		if !serveOnce(t, bin, work, raw, attempt < 3) {
			return
		}
	}
}

// serveOnce starts the server on fresh ports and checks it. It returns true only when a port was already taken
// and another attempt is allowed.
func serveOnce(t *testing.T, bin, work string, raw []byte, mayRetry bool) bool {
	t.Helper()
	data, err := os.MkdirTemp(work, "data")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(data, 0o700))
	apiPort, grpcPort, agentPort := freePort(t), freePort(t), freePort(t)
	conf := strings.ReplaceAll(string(raw), serverDataDir, data)
	conf = strings.Replace(conf, "agent_server:\n", "agent_server:\n  port: "+strconv.Itoa(agentPort)+"\n", 1)
	conf += "grpc:\n  port: " + strconv.Itoa(grpcPort) + "\n"
	confPath := filepath.Join(work, "pi.yaml")
	require.NoError(t, os.WriteFile(confPath, []byte(conf), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--serve", "--config", confPath, "--log-format", "text")
	cmd.Dir = data
	cmd.Env = append(os.Environ(),
		"PI_CONTROLLER_API_PORT="+strconv.Itoa(apiPort),
		"PI_CONTROLLER_ADMIN_PASSWORD=Install-Test-Pass-1",
		"PI_CONTROLLER_ENVIRONMENT=", // the production defaults, as on an installed node
	)
	logFile, err := os.Create(filepath.Join(work, "pi.log"))
	require.NoError(t, err)
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	require.NoError(t, cmd.Start())
	exited := make(chan error, 1)
	done := make(chan struct{})
	go func() { exited <- cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // the node's own certificate is self-signed
	}
	url := "https://127.0.0.1:" + strconv.Itoa(apiPort) + "/health"
	deadline := time.Now().Add(60 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			log, _ := os.ReadFile(logFile.Name())
			if mayRetry && strings.Contains(string(log), "address already in use") {
				return true
			}
			t.Fatalf("the server stopped at start-up (%v):\n%s", err, log)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.FileExists(t, filepath.Join(data, "tls", "server.crt"), "the node made its own certificate")
			plain, perr := (&http.Client{Timeout: 3 * time.Second}).Get("http://127.0.0.1:" + strconv.Itoa(apiPort) + "/health")
			if perr == nil {
				defer plain.Body.Close()
				assert.NotEqual(t, http.StatusOK, plain.StatusCode, "the API must not answer plain HTTP")
			}
			return false
		}
		last = err
		time.Sleep(300 * time.Millisecond)
	}
	log, _ := os.ReadFile(logFile.Name())
	t.Fatalf("the UI did not answer over HTTPS: %v\n%s", last, log)
	return false
}
