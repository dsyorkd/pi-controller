package controller

import (
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

// These tests run beside the tests of other packages on the same machine, so a port chosen by number, or chosen by
// listening and closing again, can be taken by someone else before the node starts. reservePort picks a port the
// system hands out and keeps it, and the forwarding port beside it, open until the node takes them over
// (heldReplicationListeners), so nothing else can have them in between.

type heldPorts struct{ raft, forward net.Listener }

var (
	heldMu sync.Mutex
	held   = map[string]*heldPorts{}
)

func init() { heldReplicationListeners = takeHeld }

// reservePort returns a Raft port and holds it and the port after it (the forwarding port) for the rest of the test or
// until a node takes them.
func reservePort(t *testing.T) int {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := l.Addr().(*net.TCPAddr).Port
		f, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port+replicated.ForwardPortOffset)))
		if err != nil {
			_ = l.Close()
			continue
		}
		at := l.Addr().String()
		heldMu.Lock()
		held[at] = &heldPorts{raft: l, forward: f}
		heldMu.Unlock()
		t.Cleanup(func() {
			_ = l.Close()
			_ = f.Close()
			heldMu.Lock()
			delete(held, at)
			heldMu.Unlock()
		})
		return port
	}
	require.FailNow(t, "no pair of neighbouring free ports after 100 tries")
	return 0
}

// replAddr is the Raft address of the node the configuration describes.
func replAddr(t *testing.T, cfg *config.Config) string {
	t.Helper()
	addr, err := raftAddress(cfg)
	require.NoError(t, err)
	return addr
}

// takeHeld hands a node the listeners held for its address. A node that starts again on an address it had before has
// none held, and binds the Raft address again here, for a few seconds if the system is slow to release it; the
// forwarding listener is then left to the node.
func takeHeld(addr string) (raft, forward net.Listener) {
	heldMu.Lock()
	h := held[addr]
	if h != nil {
		raft, h.raft = h.raft, nil
		forward, h.forward = h.forward, nil
	}
	heldMu.Unlock()
	if raft != nil {
		return raft, forward
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ln, err := net.Listen("tcp", addr); err == nil {
			return ln, forward
		}
	}
	return nil, forward
}

// claimForward takes the forwarding listener held for the node the configuration describes, so a test can keep it busy.
func claimForward(t *testing.T, cfg *config.Config) net.Listener {
	t.Helper()
	heldMu.Lock()
	defer heldMu.Unlock()
	h := held[replAddr(t, cfg)]
	require.NotNil(t, h)
	ln := h.forward
	h.forward = nil
	return ln
}
