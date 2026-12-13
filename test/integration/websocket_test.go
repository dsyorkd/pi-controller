package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
)

// wsEvent is a decoded server message.
type wsEvent struct {
	Type    string          `json:"type"`
	Topic   string          `json:"topic"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
}

func dialWS(t *testing.T, ts *httptest.Server, protocols ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protocols, HandshakeTimeout: 5 * time.Second}
	conn, resp, err := d.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", nil)
	if conn != nil {
		t.Cleanup(func() { conn.Close() })
	}
	return conn, resp, err
}

func nextEvent(t *testing.T, conn *websocket.Conn) wsEvent {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	var ev wsEvent
	require.NoError(t, conn.ReadJSON(&ev))
	return ev
}

func subscribe(t *testing.T, conn *websocket.Conn, topics ...string) {
	t.Helper()
	payload, _ := json.Marshal(map[string][]string{"topics": topics})
	require.NoError(t, conn.WriteJSON(map[string]interface{}{"type": "subscribe", "payload": json.RawMessage(payload), "request_id": "r1"}))
	ev := nextEvent(t, conn)
	require.Equal(t, "subscribed", ev.Type, string(ev.Payload))
}

func newWSServer(t *testing.T) (*api.Server, *httptest.Server) {
	srv := newAuthServer(t)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	return srv, ts
}

func TestWebSocketRequiresAuth(t *testing.T) {
	srv, ts := newWSServer(t)
	admin := login(t, srv)

	_, resp, err := dialWS(t, ts)
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	_, resp, err = dialWS(t, ts, "bearer", "not-a-token")
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// A refresh token is not an access token
	_, resp, err = dialWS(t, ts, "bearer", admin.RefreshToken)
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// The token in the URL is not accepted (it would leak into logs)
	d := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	_, resp, err = d.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws?access_token="+admin.AccessToken, nil)
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	conn, _, err := dialWS(t, ts, "bearer", admin.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "bearer", conn.Subprotocol())
}

func TestWebSocketProtocol(t *testing.T) {
	srv, ts := newWSServer(t)
	admin := login(t, srv)
	conn, _, err := dialWS(t, ts, "bearer", admin.AccessToken)
	require.NoError(t, err)

	require.NoError(t, conn.WriteJSON(map[string]string{"type": "ping", "request_id": "p1"}))
	assert.Equal(t, "pong", nextEvent(t, conn).Type)

	require.NoError(t, conn.WriteJSON(map[string]interface{}{"type": "subscribe", "payload": map[string][]string{"topics": {"bogus"}}}))
	assert.Equal(t, "error", nextEvent(t, conn).Type)

	require.NoError(t, conn.WriteJSON(map[string]string{"type": "nope"}))
	assert.Equal(t, "error", nextEvent(t, conn).Type)

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("not json")))
	assert.Equal(t, "error", nextEvent(t, conn).Type)
}

func TestWebSocketPublishesChanges(t *testing.T) {
	srv, ts := newWSServer(t)
	admin := login(t, srv)

	all, _, err := dialWS(t, ts, "bearer", admin.AccessToken)
	require.NoError(t, err)
	subscribe(t, all, "*")

	nodesOnly, _, err := dialWS(t, ts, "bearer", admin.AccessToken)
	require.NoError(t, err)
	subscribe(t, nodesOnly, "nodes")

	unsubscribed, _, err := dialWS(t, ts, "bearer", admin.AccessToken)
	require.NoError(t, err)

	post := func(path string, body interface{}) json.RawMessage {
		w := postJSON(t, srv, path, body, admin.AccessToken)
		require.Less(t, w.Code, 300, w.Body.String())
		return json.RawMessage(w.Body.Bytes())
	}
	idOf := func(raw json.RawMessage) uint {
		var v struct {
			ID uint `json:"id"`
		}
		require.NoError(t, json.Unmarshal(raw, &v))
		return v.ID
	}

	// Cluster created: only the "*" client sees it.
	post("/api/v1/clusters", map[string]string{"name": "lab"})
	ev := nextEvent(t, all)
	assert.Equal(t, "event", ev.Type)
	assert.Equal(t, "clusters", ev.Topic)
	assert.Equal(t, "cluster.created", ev.Event)
	assert.Contains(t, string(ev.Payload), `"name":"lab"`)

	// Node created, provisioned, deprovisioned.
	nodeRaw := post("/api/v1/nodes", map[string]interface{}{
		"name": "pi-1", "ip_address": "10.0.0.9", "mac_address": "02:00:00:00:00:09", "role": "worker",
	})
	nodeID := idOf(nodeRaw)
	ev = nextEvent(t, all)
	assert.Equal(t, "node.created", ev.Event)
	ev = nextEvent(t, nodesOnly) // the nodes-only client never saw the cluster event
	assert.Equal(t, "nodes", ev.Topic)
	assert.Equal(t, "node.created", ev.Event)

	post(fmt.Sprintf("/api/v1/nodes/%d/provision", nodeID), map[string]uint{"cluster_id": 1})
	ev = nextEvent(t, all)
	assert.Equal(t, "node.updated", ev.Event)
	assert.Contains(t, string(ev.Payload), `"cluster_id":1`)

	post(fmt.Sprintf("/api/v1/nodes/%d/deprovision", nodeID), map[string]string{})
	ev = nextEvent(t, all)
	assert.Equal(t, "node.updated", ev.Event)
	assert.NotContains(t, string(ev.Payload), `"cluster_id"`)
	assert.Contains(t, string(ev.Payload), `"status":"discovered"`)

	// GPIO device created and written.
	gpioRaw := post("/api/v1/gpio", map[string]interface{}{
		"name": "led", "node_id": nodeID, "pin_number": 18, "direction": "output", "device_type": "digital", "pull_mode": "none",
	})
	ev = nextEvent(t, all)
	assert.Equal(t, "gpio", ev.Topic)
	assert.Equal(t, "gpio.created", ev.Event)

	post(fmt.Sprintf("/api/v1/gpio/%d/write", idOf(gpioRaw)), map[string]int{"value": 1})
	ev = nextEvent(t, all)
	assert.Equal(t, "gpio.value", ev.Event)
	assert.Contains(t, string(ev.Payload), `"value":1`)
	assert.Contains(t, string(ev.Payload), `"pin_number":18`)

	// Deleting a cluster sends just its id.
	req, err := http.NewRequest("DELETE", "/api/v1/clusters/1", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+admin.AccessToken)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	ev = nextEvent(t, all)
	assert.Equal(t, "cluster.deleted", ev.Event)
	assert.JSONEq(t, `{"id":1}`, string(ev.Payload))

	// The nodes-only client saw nothing else, and the unsubscribed one nothing at all.
	require.NoError(t, nodesOnly.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	for {
		var extra wsEvent
		if err := nodesOnly.ReadJSON(&extra); err != nil {
			break
		}
		assert.Equal(t, "nodes", extra.Topic, "nodes-only client got %s", extra.Event)
	}
	require.NoError(t, unsubscribed.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	var none wsEvent
	assert.Error(t, unsubscribed.ReadJSON(&none))
}
