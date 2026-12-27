package api

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIServerHasAHeaderTimeoutShorterThanTheReadTimeout(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler(), 60*time.Second, 60*time.Second, readHeaderTimeout)
	assert.Equal(t, 15*time.Second, srv.ReadHeaderTimeout)
	assert.Less(t, srv.ReadHeaderTimeout, srv.ReadTimeout)
}

func TestAClientThatNeverFinishesItsHeadersIsDisconnected(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := newHTTPServer("", http.NotFoundHandler(), 10*time.Second, 10*time.Second, 200*time.Millisecond)
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()

	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n")) // headers never end
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	start := time.Now()
	buf := make([]byte, 512)
	_, _ = c.Read(buf) // the server answers 408 or just closes
	assert.Less(t, time.Since(start), 3*time.Second, "the connection must end long before the 10 s read timeout")
}
