package api

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tlsRecordHandshake is the first byte of every TLS connection (the record type
// "handshake"). Plain HTTP starts with a letter, so one byte tells them apart.
const tlsRecordHandshake = 0x16

const (
	plainHTTPSniffTimeout = 10 * time.Second
	plainHTTPMaxRequest   = 16 << 10
	plainHTTPBadRequest   = "HTTP/1.1 400 Bad Request\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: 29\r\nConnection: close\r\n\r\nThis port only accepts https.\n"
)

// plainHTTPListener lets a TLS port answer a browser that typed http:// with a
// redirect to the same address over https, instead of Go's bare "client sent an
// HTTP request to an HTTPS server" error.
//
// It serves nothing else over plain http: no pages, no API, and it never reads a
// request body or cookies. Only a GET or HEAD gets the redirect; anything else is
// refused. Connections that start like TLS are passed on unchanged.
type plainHTTPListener struct {
	net.Listener
	names func() []string

	conns chan net.Conn
	errs  chan error
	done  chan struct{}
	once  sync.Once
}

// newPlainHTTPListener wraps inner. names returns extra host names this node is
// known by (such as the one in api.public_url); it may be nil.
func newPlainHTTPListener(inner net.Listener, names func() []string) *plainHTTPListener {
	l := &plainHTTPListener{
		Listener: inner,
		names:    names,
		conns:    make(chan net.Conn),
		errs:     make(chan error),
		done:     make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

// Accept returns the next connection that looks like TLS.
func (l *plainHTTPListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops the listener.
func (l *plainHTTPListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// acceptLoop keeps accepting. A temporary error (such as running out of file
// handles) is passed on and retried after a short back-off, as net/http does;
// only a closed or permanent error ends the loop.
func (l *plainHTTPListener) acceptLoop() {
	var delay time.Duration
	for {
		c, err := l.Listener.Accept()
		if err == nil {
			delay = 0
			go l.classify(c)
			continue
		}
		if !l.report(err) || !isTemporary(err) {
			return
		}
		delay = nextAcceptDelay(delay)
		select {
		case <-time.After(delay):
		case <-l.done:
			return
		}
	}
}

// report hands an Accept error to the caller; false means the listener is closed.
func (l *plainHTTPListener) report(err error) bool {
	select {
	case l.errs <- err:
		return true
	case <-l.done:
		return false
	}
}

func isTemporary(err error) bool {
	if errors.Is(err, net.ErrClosed) {
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Temporary() //nolint:staticcheck // same test net/http uses
}

// nextAcceptDelay doubles from 5 ms up to 1 s.
func nextAcceptDelay(d time.Duration) time.Duration {
	if d == 0 {
		return 5 * time.Millisecond
	}
	if d *= 2; d > time.Second {
		return time.Second
	}
	return d
}

// bufferedConn replays bytes already read while looking at the first one.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (l *plainHTTPListener) classify(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(plainHTTPSniffTimeout))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	if first[0] == tlsRecordHandshake {
		_ = c.SetReadDeadline(time.Time{})
		select {
		case l.conns <- &bufferedConn{Conn: c, r: br}:
		case <-l.done:
			_ = c.Close()
		}
		return
	}
	l.answerPlain(c, br)
}

// answerPlain reads one request head (never a body) and replies, then closes.
func (l *plainHTTPListener) answerPlain(c net.Conn, br *bufio.Reader) {
	defer func() { _ = c.Close() }()
	head, _ := br.Peek(br.Buffered())
	src := io.LimitReader(io.MultiReader(bytes.NewReader(head), c), plainHTTPMaxRequest)
	req, err := http.ReadRequest(bufio.NewReader(src))
	if err != nil || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
		_, _ = io.WriteString(c, plainHTTPBadRequest)
		return
	}
	target := l.redirectTarget(c, req)
	if target == "" {
		_, _ = io.WriteString(c, plainHTTPBadRequest)
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 307 Temporary Redirect\r\nLocation: "+target+
		"\r\nContent-Length: 0\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n")
}

// redirectTarget builds the https address. The host comes from the request only
// when it is one this node is known by; otherwise it is the address the client
// actually connected to, so a forged Host header cannot send anyone elsewhere.
// The port is always the one this server listens on.
func (l *plainHTTPListener) redirectTarget(c net.Conn, req *http.Request) string {
	local, ok := c.LocalAddr().(*net.TCPAddr)
	if !ok {
		return ""
	}
	host := local.IP.String()
	if h := l.knownHost(req.Host, local.IP); h != "" {
		host = h
	}
	path := req.URL.EscapedPath()
	if !strings.HasPrefix(path, "/") {
		path = "/"
	}
	out := url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(local.Port))}
	target := out.String() + path
	if req.URL.RawQuery != "" {
		target += "?" + escapeQuery(req.URL.RawQuery)
	}
	return target
}

// knownHost returns the host name in a Host header when it is the connected-to
// address, "localhost", this machine's host name (with or without .local) or a
// name from api.public_url. Otherwise it returns "".
func (l *plainHTTPListener) knownHost(hostHeader string, local net.IP) string {
	h := hostHeader
	if sh, _, err := net.SplitHostPort(hostHeader); err == nil {
		h = sh
	}
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
	if h == "" {
		return ""
	}
	if ip := net.ParseIP(h); ip != nil {
		if ip.Equal(local) {
			return local.String()
		}
		return ""
	}
	for _, n := range l.knownNames() {
		if h == n && validHostName(h) {
			return h
		}
	}
	return ""
}

func (l *plainHTTPListener) knownNames() []string {
	names := []string{"localhost"}
	if hn, err := os.Hostname(); err == nil && hn != "" {
		hn = strings.ToLower(hn)
		names = append(names, hn, hn+".local")
	}
	if l.names != nil {
		for _, n := range l.names() {
			names = append(names, strings.ToLower(n))
		}
	}
	return names
}

// validHostName accepts only letters, digits, dots and hyphens.
func validHostName(h string) bool {
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
		default:
			return false
		}
	}
	return h != ""
}

// escapeQuery percent-encodes bytes that must not appear raw in a Location header.
func escapeQuery(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		if c := q[i]; c <= 0x20 || c >= 0x7f {
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}
