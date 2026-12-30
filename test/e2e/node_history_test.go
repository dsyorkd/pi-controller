//go:build e2e

package e2e

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A real controller process with its own machine as a node: its agent answers, the watcher samples it, and the
// history endpoint returns the samples. HTTPS_PROXY names a proxy that does not exist, as on a network that has one:
// the controller must still reach its agent (agents are on the fleet's own network, never behind a proxy).
func TestNodeHistoryIsCollectedFromARealAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a real process and waits about two minutes")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "pi-controller")
	build(t, bin, "./cmd/pi-controller")

	ports := freePorts(t, 3, false)
	dir := filepath.Join(root, "node")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	cfg := fmt.Sprintf(`serve: true
app: {data_dir: %[1]s/data, environment: development}
api: {host: 127.0.0.1, port: %[2]d, auth_enabled: true}
grpc: {host: 127.0.0.1, port: %[3]d}
agent_server: {address: 0.0.0.0, port: %[4]d}
agent_client: {enabled: true, port: %[4]d, timeout: 5s}
log: {level: info, format: text, output: stdout}
`, dir, ports[0], ports[1], ports[2])
	cfgPath, logPath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "controller.log")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer logf.Close()
	cmd := exec.Command(bin, "-c", cfgPath, "--log-format", "text")
	cmd.Env = append(os.Environ(), "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "https_proxy=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1", "NO_PROXY=", "no_proxy=")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if t.Failed() {
			b, _ := os.ReadFile(logPath)
			if len(b) > 6000 {
				b = b[len(b)-6000:]
			}
			t.Logf("---- controller log (tail)\n%s", b)
		}
	})

	// With no certificate configured the node makes a self-signed one for itself, so the test does not verify it.
	base := fmt.Sprintf("https://127.0.0.1:%d", ports[0])
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}} //nolint:gosec // a throwaway self-signed certificate on loopback
	do := func(method, path, token string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, base+path, rd)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	require.Eventually(t, func() bool { c, _ := do(http.MethodGet, "/health", "", nil); return c == http.StatusOK }, 90*time.Second, 300*time.Millisecond, "controller answers /health")

	pw, err := os.ReadFile(filepath.Join(dir, "data", "initial-admin-password"))
	require.NoError(t, err)
	code, raw := do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": "admin", "password": strings.TrimSpace(string(pw))})
	require.Equal(t, http.StatusOK, code, string(raw))
	var login struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(raw, &login))

	code, raw = do(http.MethodGet, "/api/v1/nodes", login.AccessToken, nil)
	require.Equal(t, http.StatusOK, code, string(raw))
	var nodes struct {
		Nodes []struct {
			ID uint `json:"id"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(raw, &nodes))
	require.Len(t, nodes.Nodes, 1, "the machine serving the API is a node")

	// The watcher samples every 30 seconds and a sample reaches the history when its minute is over.
	path := fmt.Sprintf("/api/v1/nodes/%d/metrics/history?seconds=600", nodes.Nodes[0].ID)
	var last string
	require.Eventually(t, func() bool {
		c, body := do(http.MethodGet, path, login.AccessToken, nil)
		last = string(body)
		if c != http.StatusOK {
			return false
		}
		var h struct {
			Since  time.Time                      `json:"since"`
			Series map[string][]struct{ T int64 } `json:"series"`
		}
		if json.Unmarshal(body, &h) != nil || h.Since.IsZero() {
			return false
		}
		return len(h.Series["cpu"]) > 0 && len(h.Series["memory"]) > 0
	}, 4*time.Minute, 5*time.Second, "the history holds CPU and memory samples; last answer: %s", last)
}
