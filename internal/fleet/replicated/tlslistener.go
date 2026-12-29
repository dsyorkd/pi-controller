package replicated

import (
	"crypto/tls"
	"net"
	"sync"
	"time"
)

// maxHandshakes caps connections that have not finished the handshake, so a host
// that opens many and says nothing cannot use up this node's descriptors.
const maxHandshakes = 256

// handshakeTimeout bounds how long a connection may take to prove who it is.
var handshakeTimeout = 5 * time.Second

// tlsListener accepts TCP connections and finishes the TLS handshake for each in
// its own goroutine, with a deadline, so a silent connection never holds up the
// ones behind it and never lives forever. Accept returns only authenticated
// connections, and fails only once the listener is closed.
type tlsListener struct {
	ln      net.Listener
	cfg     *tls.Config
	ready   chan net.Conn
	done    chan struct{}
	slots   chan struct{}
	timeout time.Duration // read once, when the listener is made
	once    sync.Once
}

func listenTLS(addr string, cfg *tls.Config) (*tlsListener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return serveTLS(ln, cfg), nil
}

// serveTLS is listenTLS on a listener that is already bound.
func serveTLS(ln net.Listener, cfg *tls.Config) *tlsListener {
	l := &tlsListener{ln: ln, cfg: cfg, ready: make(chan net.Conn), done: make(chan struct{}), slots: make(chan struct{}, maxHandshakes), timeout: handshakeTimeout}
	go l.loop()
	return l
}

func (l *tlsListener) loop() {
	backoff := 5 * time.Millisecond
	for {
		c, err := l.ln.Accept()
		if err != nil {
			select {
			case <-l.done:
				return
			default:
			}
			// Out of descriptors or a passing network error: wait and try again
			// instead of giving up for good.
			time.Sleep(backoff)
			if backoff < time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 5 * time.Millisecond
		select {
		case l.slots <- struct{}{}:
			go l.handshake(c)
		default:
			_ = c.Close() // too many unauthenticated connections already
		}
	}
}

func (l *tlsListener) handshake(c net.Conn) {
	defer func() { <-l.slots }()
	tc := tls.Server(c, l.cfg)
	_ = tc.SetDeadline(time.Now().Add(l.timeout))
	if err := tc.Handshake(); err != nil {
		_ = tc.Close()
		return
	}
	_ = tc.SetDeadline(time.Time{})
	select {
	case l.ready <- tc:
	case <-l.done:
		_ = tc.Close()
	}
}

// Accept returns the next authenticated connection.
func (l *tlsListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops listening.
func (l *tlsListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.ln.Close()
}

// Addr is the listening address.
func (l *tlsListener) Addr() net.Addr { return l.ln.Addr() }
