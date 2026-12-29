package replicated

import (
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this package run beside the tests of other packages on the same machine, so a port picked by number, or
// picked by listening and closing again, can be taken by someone else before the node starts. reserve picks an
// address the system hands out and keeps it open until a node takes it over (Config.Listener, serveForward), so
// nothing else can have it in between.

type reserved struct{ raft, forward net.Listener }

var (
	reservedMu sync.Mutex
	reservedAt = map[string]*reserved{}
)

// reserve returns the address for a node's Raft traffic and holds it, and the forwarding port next to it
// (ForwardPortOffset above), open for the rest of the test or until a node takes them.
func reserve(t *testing.T) string {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		host, port, err := net.SplitHostPort(l.Addr().String())
		require.NoError(t, err)
		p, err := strconv.Atoi(port)
		require.NoError(t, err)
		f, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p+ForwardPortOffset)))
		if err != nil {
			_ = l.Close()
			continue
		}
		at := l.Addr().String()
		reservedMu.Lock()
		reservedAt[at] = &reserved{raft: l, forward: f}
		reservedMu.Unlock()
		t.Cleanup(func() {
			_ = l.Close()
			_ = f.Close()
			reservedMu.Lock()
			delete(reservedAt, at)
			reservedMu.Unlock()
		})
		return at
	}
	require.FailNow(t, "no pair of neighbouring free ports after 100 tries")
	return ""
}

// takeRaft hands over the held Raft listener for addr, or binds addr again when nothing is held for it (a node that
// starts again on the address it had before).
func takeRaft(t *testing.T, addr string) net.Listener {
	t.Helper()
	reservedMu.Lock()
	r := reservedAt[addr]
	var ln net.Listener
	if r != nil {
		ln, r.raft = r.raft, nil
	}
	reservedMu.Unlock()
	if ln != nil {
		return ln
	}
	return bindAgain(t, addr)
}

// takeForward is takeRaft for the forwarding port of the node at raftAddr.
func takeForward(t *testing.T, raftAddr string) net.Listener {
	t.Helper()
	reservedMu.Lock()
	r := reservedAt[raftAddr]
	var ln net.Listener
	if r != nil {
		ln, r.forward = r.forward, nil
	}
	reservedMu.Unlock()
	if ln != nil {
		return ln
	}
	fwd, err := ForwardAddr(raftAddr)
	require.NoError(t, err)
	return bindAgain(t, fwd)
}

// bindAgain listens on an address a node of this test had before it was stopped. The system may take a moment to
// release it, so this tries for a few seconds.
func bindAgain(t *testing.T, addr string) net.Listener {
	t.Helper()
	var ln net.Listener
	require.Eventually(t, func() bool {
		var err error
		ln, err = net.Listen("tcp", addr)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "the address of a stopped node can be used again")
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func TestAReservedAddressCannotBeTakenByAnyoneElseUntilANodeStartsOnIt(t *testing.T) {
	at := reserve(t)
	_, err := net.Listen("tcp", at)
	require.Error(t, err, "the Raft port is held")
	fwd, err := ForwardAddr(at)
	require.NoError(t, err)
	_, err = net.Listen("tcp", fwd)
	require.Error(t, err, "the forwarding port next to it is held too")

	m := newMember(t, "pi-03", at, true)
	waitLeader(t, m)
	assert.Equal(t, at, m.addr, "the node serves on the address that was reserved")
	_, err = net.Listen("tcp", at)
	require.Error(t, err, "and it holds it from then on")
}
