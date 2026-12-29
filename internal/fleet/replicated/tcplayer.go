package replicated

import (
	"net"
	"time"

	"github.com/hashicorp/raft"
)

// tcpLayer carries Raft over plain TCP on a listener the caller already holds, which is what raft.NewTCPTransport
// does for an address. It exists for tests (see Config.Listener).
type tcpLayer struct {
	ln        net.Listener
	advertise net.Addr
}

// Accept waits for a peer.
func (l *tcpLayer) Accept() (net.Conn, error) { return l.ln.Accept() }

// Close stops listening.
func (l *tcpLayer) Close() error { return l.ln.Close() }

// Addr is the address peers use to reach this node.
func (l *tcpLayer) Addr() net.Addr { return l.advertise }

// Dial connects to a peer.
func (l *tcpLayer) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", string(addr), timeout)
}
