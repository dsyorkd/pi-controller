package websocket

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	gws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

func newTestHub(t *testing.T) (*Hub, *httptest.Server) {
	gin.SetMode(gin.TestMode)
	h := NewHub(logger.Default())
	r := gin.New()
	r.GET("/ws", h.Handler())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)
	return h, ts
}

func dial(t *testing.T, ts *httptest.Server) *gws.Conn {
	conn, _, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestSlowClientIsDroppedWithoutBlockingPublish(t *testing.T) {
	h, ts := newTestHub(t)
	conn := dial(t, ts)
	require.NoError(t, conn.WriteJSON(Message{Type: TypeSubscribe, Payload: []byte(`{"topics":["nodes"]}`)}))
	require.Eventually(t, func() bool { return h.ClientCount() == 1 }, time.Second, 10*time.Millisecond)
	// Wait for the subscription to be applied (the "subscribed" reply is not read, so it also fills the buffer).
	time.Sleep(100 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Never read from conn: the server-side buffer must overflow, not block.
		for i := 0; i < sendBufferSize*50; i++ {
			h.Publish(TopicNodes, "node.updated", map[string]string{"pad": strings.Repeat("x", 4096)})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish blocked on a slow client")
	}
	assert.Eventually(t, func() bool { return h.ClientCount() == 0 }, 2*time.Second, 20*time.Millisecond)
}

func TestCloseDisconnectsClientsAndRefusesNew(t *testing.T) {
	h, ts := newTestHub(t)
	conn := dial(t, ts)
	require.Eventually(t, func() bool { return h.ClientCount() == 1 }, time.Second, 10*time.Millisecond)

	h.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, _, err := conn.ReadMessage()
	assert.Error(t, err)

	_, resp, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)
	require.Error(t, err)
	assert.Equal(t, 503, resp.StatusCode)
}

func TestConnectionEndsWhenItsTokenExpires(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHub(logger.Default())
	r := gin.New()
	r.GET("/ws", func(c *gin.Context) {
		c.Set("token_expires_at", time.Now().Add(300*time.Millisecond))
		h.Handler()(c)
	})
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)

	conn := dial(t, ts)
	require.Eventually(t, func() bool { return h.ClientCount() == 1 }, time.Second, 10*time.Millisecond)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := conn.ReadMessage()
	assert.Error(t, err, "the server closes the connection when the token expires")
	require.Eventually(t, func() bool { return h.ClientCount() == 0 }, time.Second, 10*time.Millisecond)
}

func TestCloseUserDisconnectsOnlyThatAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHub(logger.Default())
	r := gin.New()
	r.GET("/ws", func(c *gin.Context) {
		c.Set("username", c.Query("u"))
		h.Handler()(c)
	})
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)

	dialAs := func(u string) *gws.Conn {
		conn, _, err := gws.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws?u="+u, nil)
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	gone := dialAs("ops")
	kept := dialAs("admin")
	require.Eventually(t, func() bool { return h.ClientCount() == 2 }, time.Second, 10*time.Millisecond)

	assert.Equal(t, 1, h.CloseUser("ops"))
	_ = gone.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := gone.ReadMessage()
	assert.Error(t, err)
	assert.Equal(t, 1, h.ClientCount())
	_ = kept
}

func TestOpenConnectionNoticesRevocationOnItsOwn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	old := sessionCheckEvery
	sessionCheckEvery = 50 * time.Millisecond
	t.Cleanup(func() { sessionCheckEvery = old })

	var revoked atomic.Bool
	h := NewHub(logger.Default())
	r := gin.New()
	r.GET("/ws", func(c *gin.Context) {
		c.Set("session_alive", func() bool { return !revoked.Load() })
		h.Handler()(c)
	})
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)

	conn := dial(t, ts)
	require.Eventually(t, func() bool { return h.ClientCount() == 1 }, time.Second, 10*time.Millisecond)
	revoked.Store(true)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := conn.ReadMessage()
	assert.Error(t, err)
}

func TestOneAccountCannotTakeEverySlot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHub(logger.Default())
	r := gin.New()
	r.GET("/ws", func(c *gin.Context) {
		c.Set("username", c.Query("u"))
		h.Handler()(c)
	})
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)
	url := func(u string) string { return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?u=" + u }

	for i := 0; i < maxPerUser; i++ {
		conn, _, err := gws.DefaultDialer.Dial(url("viewer"), nil)
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
	}
	require.Eventually(t, func() bool { return h.ClientCount() == maxPerUser }, 2*time.Second, 10*time.Millisecond)

	_, resp, err := gws.DefaultDialer.Dial(url("viewer"), nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 503, resp.StatusCode)

	admin, _, err := gws.DefaultDialer.Dial(url("admin"), nil)
	require.NoError(t, err, "another account still gets in")
	t.Cleanup(func() { admin.Close() })
	require.Eventually(t, func() bool { return h.ClientCount() == maxPerUser+1 }, 2*time.Second, 10*time.Millisecond)
}

func TestHasSubscribersFollowsSubscriptions(t *testing.T) {
	h, ts := newTestHub(t)
	conn := dial(t, ts)
	assert.False(t, h.HasSubscribers(TopicNetwork))
	require.NoError(t, conn.WriteJSON(Message{Type: TypeSubscribe, Payload: []byte(`{"topics":["nodes"]}`)}))
	require.Eventually(t, func() bool { return h.HasSubscribers(TopicNodes) }, time.Second, 10*time.Millisecond)
	assert.False(t, h.HasSubscribers(TopicNetwork), "subscribing to nodes does not wake network work")
	require.NoError(t, conn.WriteJSON(Message{Type: TypeSubscribe, Payload: []byte(`{"topics":["network"]}`)}))
	require.Eventually(t, func() bool { return h.HasSubscribers(TopicNetwork) }, time.Second, 10*time.Millisecond)
	require.NoError(t, conn.WriteJSON(Message{Type: TypeUnsubscribe, Payload: []byte(`{"topics":["network"]}`)}))
	require.Eventually(t, func() bool { return !h.HasSubscribers(TopicNetwork) }, time.Second, 10*time.Millisecond)
}
