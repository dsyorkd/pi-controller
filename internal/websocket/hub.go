// Package websocket pushes live change events (nodes, clusters, GPIO) to
// connected clients. The Hub is mounted on the main API router, so it shares
// the API port and its authentication; see docs/websocket.md for the protocol.
package websocket

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

// Topics clients can subscribe to.
const (
	TopicNodes    = "nodes"
	TopicClusters = "clusters"
	TopicGPIO     = "gpio"
	// TopicNetwork carries network.changed: the network map changed, read it again.
	TopicNetwork = "network"
	// TopicAll subscribes to every topic.
	TopicAll = "*"
)

var knownTopics = map[string]bool{TopicNodes: true, TopicClusters: true, TopicGPIO: true, TopicNetwork: true}

// Message types.
const (
	TypeSubscribe   = "subscribe"
	TypeUnsubscribe = "unsubscribe"
	TypeSubscribed  = "subscribed"
	TypeEvent       = "event"
	TypeError       = "error"
	TypePing        = "ping"
	TypePong        = "pong"
)

const (
	maxMessageBytes  = 4096
	sendBufferSize   = 64
	maxClients       = 256
	maxPerUser       = 16
	pongWait         = 60 * time.Second
	pingPeriod       = 30 * time.Second
	writeWait        = 10 * time.Second
	tokenSubprotocol = "bearer"
)

// Message is the envelope for every message in both directions.
type Message struct {
	Type      string          `json:"type"`
	Topic     string          `json:"topic,omitempty"`   // events only
	Event     string          `json:"event,omitempty"`   // events only, e.g. "node.updated"
	Payload   json.RawMessage `json:"payload,omitempty"` // event data, or request/response body
	Timestamp time.Time       `json:"timestamp"`
	RequestID string          `json:"request_id,omitempty"` // echoed back on replies
}

type topicsRequest struct {
	Topics []string `json:"topics"`
}

type errorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Hub tracks connected clients and fans events out to them.
type Hub struct {
	log      logger.Interface
	upgrader websocket.Upgrader

	mu      sync.RWMutex
	clients map[*client]struct{}
	closed  bool
}

// NewHub creates a Hub.
func NewHub(log logger.Interface) *Hub {
	return &Hub{
		log:     log.WithField("component", "websocket"),
		clients: make(map[*client]struct{}),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			Subprotocols:    []string{tokenSubprotocol},
			// Connections are authenticated with a bearer token, not cookies,
			// so a cross-origin page cannot ride on the user's session.
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}
}

// full reports whether a new connection for this account would be refused.
func (h *Hub) full(username string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.fullLocked(username)
}

// fullLocked is full for a caller that holds h.mu. It also refuses once the
// hub is closed. One account may hold at most maxPerUser connections, so a
// single viewer cannot use up every slot.
func (h *Hub) fullLocked(username string) bool {
	if h.closed || len(h.clients) >= maxClients {
		return true
	}
	n := 0
	for cl := range h.clients {
		if cl.username == username {
			n++
		}
	}
	return n >= maxPerUser
}

// Handler upgrades the request to a WebSocket. Mount it behind the API's
// authentication middleware.
func (h *Hub) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		username := c.GetString("username")
		if h.full(username) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Service Unavailable", "message": "too many connections"})
			return
		}

		conn, err := h.upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			h.log.WithError(err).Debug("WebSocket upgrade failed")
			return
		}

		cl := &client{username: username, hub: h, conn: conn, send: make(chan []byte, sendBufferSize), done: make(chan struct{}), topics: map[string]bool{}}
		// The check above only saves an upgrade; this one, under the same lock
		// as the insert, is what enforces the limits.
		h.mu.Lock()
		if h.fullLocked(username) {
			h.mu.Unlock()
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "too many connections"), time.Now().Add(writeWait))
			_ = conn.Close()
			return
		}
		h.clients[cl] = struct{}{}
		h.mu.Unlock()

		// The token that opened this connection expires; so does the connection.
		if exp, ok := c.Get("token_expires_at"); ok {
			if t, ok := exp.(time.Time); ok {
				timer := time.AfterFunc(time.Until(t), cl.close)
				defer timer.Stop()
			}
		}

		// Revocation can happen on another node, so check back now and then.
		if alive, ok := c.Get("session_alive"); ok {
			if check, ok := alive.(func() bool); ok {
				go cl.watchSession(check)
			}
		}

		go cl.writePump()
		cl.readPump() // returns when the connection ends
	}
}

// Publish sends an event to every client subscribed to topic. payload is
// marshalled immediately, so callers may reuse it afterwards. Publish never
// blocks: a client that cannot keep up is disconnected.
func (h *Hub) Publish(topic, event string, payload interface{}) {
	raw, err := json.Marshal(payload)
	if err != nil {
		h.log.WithError(err).Error("Failed to marshal event payload")
		return
	}
	data, err := json.Marshal(Message{Type: TypeEvent, Topic: topic, Event: event, Payload: raw, Timestamp: time.Now().UTC()})
	if err != nil {
		h.log.WithError(err).Error("Failed to marshal event")
		return
	}

	h.mu.RLock()
	var slow []*client
	for cl := range h.clients {
		if !cl.subscribedTo(topic) {
			continue
		}
		select {
		case cl.send <- data:
		default:
			slow = append(slow, cl)
		}
	}
	h.mu.RUnlock()

	for _, cl := range slow {
		h.log.WithField("remote", cl.conn.RemoteAddr().String()).Warn("Dropping slow WebSocket client")
		cl.close()
	}
}

// HasSubscribers reports whether any client is subscribed to topic, by name or
// through "*". Work that only serves live viewers can skip itself when it is false.
func (h *Hub) HasSubscribers(topic string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for cl := range h.clients {
		if cl.subscribedTo(topic) {
			return true
		}
	}
	return false
}

// CloseUser disconnects every connection opened by the named account, for when
// its sessions are revoked. It returns how many it closed.
func (h *Hub) CloseUser(username string) int {
	if username == "" {
		return 0
	}
	h.mu.RLock()
	var match []*client
	for cl := range h.clients {
		if cl.username == username {
			match = append(match, cl)
		}
	}
	h.mu.RUnlock()
	for _, cl := range match {
		cl.close()
	}
	return len(match)
}

// ClientCount returns the number of connected clients.
func (h *Hub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// Close disconnects every client and refuses new connections.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	clients := make([]*client, 0, len(h.clients))
	for cl := range h.clients {
		clients = append(clients, cl)
	}
	h.mu.Unlock()
	for _, cl := range clients {
		cl.close()
	}
}

func (h *Hub) remove(cl *client) {
	h.mu.Lock()
	delete(h.clients, cl)
	h.mu.Unlock()
}

type client struct {
	username string
	hub      *Hub
	conn     *websocket.Conn
	send     chan []byte
	done     chan struct{}
	once     sync.Once

	mu     sync.RWMutex
	topics map[string]bool
}

// close is safe to call from any goroutine, any number of times.
func (c *client) close() {
	c.once.Do(func() {
		close(c.done)
		c.hub.remove(c)
		_ = c.conn.Close()
	})
}

// sessionCheckPeriod is how often an open connection re-checks its session.
const sessionCheckPeriod = 30 * time.Second

var sessionCheckEvery = sessionCheckPeriod

// watchSession closes the connection once its session has been revoked.
func (c *client) watchSession(alive func() bool) {
	t := time.NewTicker(sessionCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			if !alive() {
				c.close()
				return
			}
		}
	}
}

func (c *client) subscribedTo(topic string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.topics[topic] || c.topics[TopicAll]
}

func (c *client) reply(msg Message) {
	msg.Timestamp = time.Now().UTC()
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case c.send <- data:
	default:
		c.close()
	}
}

func (c *client) replyError(requestID string, code int, message string) {
	body, _ := json.Marshal(errorBody{Code: code, Message: message})
	c.reply(Message{Type: TypeError, Payload: body, RequestID: requestID})
}

func (c *client) activeTopics() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.topics))
	for t := range c.topics {
		out = append(out, t)
	}
	return out
}

func (c *client) readPump() {
	defer c.close()
	c.conn.SetReadLimit(maxMessageBytes)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		// Any traffic shows the peer is alive.
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))

		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			c.replyError("", http.StatusBadRequest, "invalid message format")
			continue
		}
		c.handle(msg)
	}
}

func (c *client) handle(msg Message) {
	switch msg.Type {
	case TypePing:
		c.reply(Message{Type: TypePong, RequestID: msg.RequestID})

	case TypeSubscribe, TypeUnsubscribe:
		var req topicsRequest
		if err := json.Unmarshal(msg.Payload, &req); err != nil || len(req.Topics) == 0 {
			c.replyError(msg.RequestID, http.StatusBadRequest, `payload must be {"topics": [...]}`)
			return
		}
		for _, t := range req.Topics {
			if t != TopicAll && !knownTopics[t] {
				c.replyError(msg.RequestID, http.StatusBadRequest, "unknown topic: "+t)
				return
			}
		}
		c.mu.Lock()
		for _, t := range req.Topics {
			if msg.Type == TypeSubscribe {
				c.topics[t] = true
			} else {
				delete(c.topics, t)
			}
		}
		c.mu.Unlock()
		body, _ := json.Marshal(topicsRequest{Topics: c.activeTopics()})
		c.reply(Message{Type: TypeSubscribed, Payload: body, RequestID: msg.RequestID})

	default:
		c.replyError(msg.RequestID, http.StatusBadRequest, "unknown message type")
	}
}

func (c *client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.close()
	}()
	for {
		select {
		case data := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			_ = c.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""))
			return
		}
	}
}
