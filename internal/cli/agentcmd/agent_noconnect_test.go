package agentcmd

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The agent never dials the control plane's port: the control plane dials the agent. An earlier heartbeat did, had no
// TLS, and logged "failed to connect" for ever against a control plane that serves TLS.
func TestTheAgentDoesNotConnectToTheControlPlanePort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	var dials atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()
	host, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "agent.token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(strings.Repeat("t", 40)+"\n"), 0o600))
	own, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, ownPort, err := net.SplitHostPort(own.Addr().String())
	require.NoError(t, err)
	require.NoError(t, own.Close())
	cfg := filepath.Join(dir, "agent.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf(
		"grpc_client: {server_address: %s, server_port: %s, insecure: true}\nagent_server: {address: 127.0.0.1, port: %s, enable_gpio: true, auth_token_file: %s}\n",
		host, port, ownPort, tokenFile)), 0o600))

	done := make(chan error, 1)
	go func() {
		done <- Run(Options{ConfigFile: cfg, LogLevel: "error", LogFormat: "text"}, rootCmd, nil)
	}()
	time.Sleep(3 * time.Second)
	select {
	case err := <-done:
		t.Fatalf("the agent stopped by itself: %v", err)
	default:
	}
	assert.Zero(t, dials.Load(), "nothing connected to the control plane's port")

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM)) // the agent handles it and stops
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent did not stop")
	}
}
