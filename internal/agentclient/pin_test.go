package agentclient

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type netAgent struct {
	pb.UnimplementedPiAgentServiceServer
}

func (netAgent) GetNetworkInfo(context.Context, *pb.GetNetworkInfoRequest) (*pb.GetNetworkInfoResponse, error) {
	return &pb.GetNetworkInfoResponse{}, nil
}

// serveAgent runs an agent-like gRPC server on addr, over TLS with the
// certificate in dir, or in plaintext when dir is empty.
func serveAgent(t *testing.T, addr, dir string) (stop func()) {
	t.Helper()
	var opts []grpc.ServerOption
	if dir != "" {
		cert, key, _, err := agent.EnsureSelfSigned(dir)
		require.NoError(t, err)
		creds, err := credentials.NewServerTLSFromFile(cert, key)
		require.NoError(t, err)
		opts = append(opts, grpc.Creds(creds))
	}
	var ln net.Listener
	var err error
	for i := 0; i < 50; i++ { // the previous server on this port may still be closing
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.NoError(t, err)
	srv := grpc.NewServer(opts...)
	pb.RegisterPiAgentServiceServer(srv, netAgent{})
	go func() { _ = srv.Serve(ln) }()
	var once sync.Once
	stop = func() { once.Do(srv.Stop) }
	t.Cleanup(stop)
	return stop
}

func freeAddr(t *testing.T) (string, int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), port
}

func call(c *Client) error {
	_, err := c.NetworkInfo(context.Background(), &models.Node{ID: 7, IPAddress: "127.0.0.1"})
	return err
}

func TestFirstConnectionPinsTheAgentCertificate(t *testing.T) {
	addr, port := freeAddr(t)
	dir := t.TempDir()
	serveAgent(t, addr, dir)
	_, _, want, err := agent.EnsureSelfSigned(dir)
	require.NoError(t, err)

	pins := &MemPins{}
	c := New(port, 2*time.Second, WithPins(pins))
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, call(c))

	got, ok := pins.Pin(7)
	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestAJoinedNodeIsPinnedBeforeAnyConnection(t *testing.T) {
	addr, port := freeAddr(t)
	dir := t.TempDir()
	serveAgent(t, addr, dir)
	_, _, fp, err := agent.EnsureSelfSigned(dir)
	require.NoError(t, err)

	pins := &MemPins{}
	require.NoError(t, pins.SetPin(7, fp))
	c := New(port, 2*time.Second, WithPins(pins))
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, call(c))
}

func TestAnotherMachineOnThePinnedAddressIsRefused(t *testing.T) {
	addr, port := freeAddr(t)
	serveAgent(t, addr, t.TempDir()) // an impostor with its own certificate

	pins := &MemPins{}
	require.NoError(t, pins.SetPin(7, "00"+fmt.Sprintf("%062x", 1)))
	c := New(port, 2*time.Second, WithPins(pins))
	t.Cleanup(func() { _ = c.Close() })
	err := call(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the one pinned")
}

// An agent from before this change serves plaintext. It keeps working until it
// is upgraded; then it is pinned, and from then on cannot be downgraded.
func TestUpgradePathFromPlaintext(t *testing.T) {
	old := legacyRecheck
	legacyRecheck = 0
	t.Cleanup(func() { legacyRecheck = old })

	addr, port := freeAddr(t)
	stop := serveAgent(t, addr, "")
	pins := &MemPins{}
	var warned []string
	c := New(port, 2*time.Second, WithPins(pins), WithLegacy(func(*models.Node) bool { return true }), WithWarn(func(f string, a ...interface{}) { warned = append(warned, fmt.Sprintf(f, a...)) }))
	t.Cleanup(func() { _ = c.Close() })

	// 1. the old agent still works, with a warning, and nothing is pinned
	require.NoError(t, call(c))
	_, pinned := pins.Pin(7)
	assert.False(t, pinned)
	require.NotEmpty(t, warned)
	assert.Contains(t, warned[0], "plaintext")

	// 2. the agent is upgraded: the next call pins it and uses TLS
	stop()
	dir := t.TempDir()
	stop = serveAgent(t, addr, dir)
	require.NoError(t, call(c))
	_, _, want, err := agent.EnsureSelfSigned(dir)
	require.NoError(t, err)
	got, pinned := pins.Pin(7)
	require.True(t, pinned)
	assert.Equal(t, want, got)

	// 3. something answers in plaintext on that address again: refused
	stop()
	serveAgent(t, addr, "")
	require.Error(t, call(c), "a pinned node must never be reached in plaintext")
}

// plainCounter is a plaintext "agent" that counts the calls it receives.
func plainCounter(t *testing.T, addr string) *int32 {
	t.Helper()
	var n int32
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (interface{}, error) {
		atomic.AddInt32(&n, 1)
		return h(ctx, req)
	}))
	pb.RegisterPiAgentServiceServer(srv, netAgent{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return &n
}

// A node that is not marked legacy is never reached in plaintext, whatever
// stops its TLS probe: nothing may be sent to whoever answered.
func TestANewNodeIsNeverContactedInPlaintext(t *testing.T) {
	addr, port := freeAddr(t)
	calls := plainCounter(t, addr)

	for name, opts := range map[string][]Option{
		"no legacy policy":    nil,
		"policy says not old": {WithLegacy(func(*models.Node) bool { return false })},
	} {
		t.Run(name, func(t *testing.T) {
			c := New(port, 2*time.Second, append([]Option{WithToken("secret")}, opts...)...)
			t.Cleanup(func() { _ = c.Close() })
			require.Error(t, call(c))
			_, pinned := c.pins.Pin(7)
			assert.False(t, pinned)
		})
	}
	assert.Zero(t, atomic.LoadInt32(calls), "the plaintext listener must receive no calls")
}

// A connection reset during the probe is not a reason to fall back either.
func TestAResetProbeDoesNotDowngradeANewNode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var accepted int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&accepted, 1)
			_ = conn.Close() // reset the handshake
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	c := New(port, time.Second, WithToken("secret"))
	t.Cleanup(func() { _ = c.Close() })
	require.Error(t, call(c))
	assert.EqualValues(t, 1, atomic.LoadInt32(&accepted), "only the probe connected; no call was attempted")
}

func TestUnreachableAgentIsNotTreatedAsLegacy(t *testing.T) {
	_, port := freeAddr(t) // nothing listens
	c := New(port, 500*time.Millisecond)
	t.Cleanup(func() { _ = c.Close() })
	require.Error(t, call(c))
	_, pinned := c.pins.Pin(7)
	assert.False(t, pinned)
}

func TestDropPinsForgetsStateAndLocksOfOneAddress(t *testing.T) {
	c := New(50051, 0)
	c.configured["10.0.0.1:50051/4"] = pinSetup{}
	c.configured["10.0.0.2:50051/4"] = pinSetup{}
	c.pinLocks.Store("10.0.0.1:50051/4", new(sync.Mutex))
	held := new(sync.Mutex)
	held.Lock()
	c.pinLocks.Store("10.0.0.1:50051/5", held)
	c.pinLocks.Store("10.0.0.2:50051/4", new(sync.Mutex))

	c.dropPins("10.0.0.1:50051")

	assert.NotContains(t, c.configured, "10.0.0.1:50051/4")
	assert.Contains(t, c.configured, "10.0.0.2:50051/4")
	_, gone := c.pinLocks.Load("10.0.0.1:50051/4")
	assert.False(t, gone)
	v, inUse := c.pinLocks.Load("10.0.0.1:50051/5")
	assert.True(t, inUse, "a lock that is held survives an address change")
	assert.Same(t, held, v)
	_, kept := c.pinLocks.Load("10.0.0.2:50051/4")
	assert.True(t, kept)
}
