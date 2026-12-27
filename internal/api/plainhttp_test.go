package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const plainHTTPSecret = "secret page body"

func plainHTTPServer(t *testing.T, names func() []string) (*httptest.Server, int) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, plainHTTPSecret)
	}))
	srv.Listener = newPlainHTTPListener(srv.Listener, names)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, srv.Listener.Addr().(*net.TCPAddr).Port
}

// rawPlain sends text over a plain TCP connection and returns the whole reply.
func rawPlain(t *testing.T, port int, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, request)
	require.NoError(t, err)
	out, _ := io.ReadAll(bufio.NewReader(c))
	return string(out)
}

func TestPlainHTTPGetRedirectsToHTTPSOnTheSamePort(t *testing.T) {
	_, port := plainHTTPServer(t, nil)
	p := strconv.Itoa(port)

	out := rawPlain(t, port, "GET /trust?x=1 HTTP/1.1\r\nHost: 127.0.0.1:"+p+"\r\n\r\n")

	assert.True(t, strings.HasPrefix(out, "HTTP/1.1 307 "), out)
	assert.Contains(t, out, "Location: https://127.0.0.1:"+p+"/trust?x=1\r\n")
	assert.NotContains(t, out, plainHTTPSecret, "no page content is served over plain http")
}

func TestPlainHTTPIgnoresAForgedHostHeader(t *testing.T) {
	_, port := plainHTTPServer(t, nil)
	p := strconv.Itoa(port)

	otherIP := net.IPv4(10, 9, 9, 9).String()
	for _, host := range []string{"evil.example", "evil.example:" + p, otherIP, "127.0.0.1.evil.example", "localhost@evil.example"} {
		out := rawPlain(t, port, "GET /login HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		assert.Contains(t, out, "Location: https://127.0.0.1:"+p+"/login\r\n", host)
		assert.NotContains(t, out, "evil", host)
	}
}

func TestPlainHTTPKeepsAKnownNameButNeverAnotherPort(t *testing.T) {
	_, port := plainHTTPServer(t, func() []string { return []string{"Pi.Home.Example"} })
	p := strconv.Itoa(port)

	out := rawPlain(t, port, "GET /trust HTTP/1.1\r\nHost: pi.home.example:9999\r\n\r\n")
	assert.Contains(t, out, "Location: https://pi.home.example:"+p+"/trust\r\n")

	out = rawPlain(t, port, "GET /trust HTTP/1.1\r\nHost: localhost\r\n\r\n")
	assert.Contains(t, out, "Location: https://localhost:"+p+"/trust\r\n")
}

func TestPlainHTTPRefusesAnythingButGetAndHead(t *testing.T) {
	_, port := plainHTTPServer(t, nil)

	for _, method := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
		out := rawPlain(t, port, method+" /api/v1/auth/login HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 4\r\n\r\npass")
		assert.True(t, strings.HasPrefix(out, "HTTP/1.1 400 "), method+": "+out)
		assert.NotContains(t, out, "Location:", method)
	}
	out := rawPlain(t, port, "not http at all\r\n\r\n")
	assert.True(t, strings.HasPrefix(out, "HTTP/1.1 400 "), out)
}

func TestPlainHTTPHeadGetsTheRedirectToo(t *testing.T) {
	_, port := plainHTTPServer(t, nil)
	out := rawPlain(t, port, "HEAD / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	assert.Contains(t, out, "Location: https://127.0.0.1:"+strconv.Itoa(port)+"/\r\n")
}

func TestPlainHTTPLeavesHTTPSAlone(t *testing.T) {
	srv, _ := plainHTTPServer(t, nil)

	resp, err := srv.Client().Get(srv.URL + "/anything")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, plainHTTPSecret, string(body))
}

func TestPlainHTTPRedirectUsesTheConnectedAddressForOtherNames(t *testing.T) {
	l := &plainHTTPListener{}
	mine, other := net.IPv4(192, 0, 2, 1), net.IPv4(192, 0, 2, 2)

	assert.Equal(t, "", l.knownHost("example.org", mine))
	assert.Equal(t, mine.String(), l.knownHost(mine.String()+":8080", mine))
	assert.Equal(t, "", l.knownHost(other.String(), mine))
	assert.Equal(t, "", l.knownHost("", mine))
}
