package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// TopicNetwork and EventNetworkChanged tell live clients to re-read the map.
const (
	TopicNetwork        = "network"
	EventNetworkChanged = "network.changed"
)

// networkEvents is what the watcher needs from the WebSocket hub.
type networkEvents interface {
	EventPublisher
	HasSubscribers(topic string) bool
}

// NetworkChangedEvent carries no map data, only a revision: clients re-read
// the map over REST, so the socket stays tiny and permissions stay in one place.
type NetworkChangedEvent struct {
	Revision string `json:"revision"`
}

// NetworkWatcher notices when the network map changes and says so. It does no
// work while nobody is subscribed to the network topic, so an idle controller
// on a small node never polls its agents or its clusters for this.
type NetworkWatcher struct {
	svc      *NetworkService
	ev       networkEvents
	interval time.Duration

	mu     sync.Mutex
	last   string
	cancel context.CancelFunc
	done   chan struct{}
}

// NewNetworkWatcher creates a watcher. Interval is how often it looks while
// someone is watching; the map itself is cached, so this stays cheap.
func NewNetworkWatcher(svc *NetworkService, ev networkEvents, interval time.Duration) *NetworkWatcher {
	return &NetworkWatcher{svc: svc, ev: ev, interval: interval}
}

// Start begins watching in the background.
func (w *NetworkWatcher) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		t := time.NewTicker(w.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.Check(ctx)
			}
		}
	}()
}

// Close stops the watcher and waits for it.
func (w *NetworkWatcher) Close() {
	if w.cancel != nil {
		w.cancel()
		<-w.done
	}
}

// Check builds the map once, if anyone is watching, and publishes when it
// differs from what was last published. The first look after a quiet period
// only records a baseline: a client that just subscribed has already fetched.
func (w *NetworkWatcher) Check(ctx context.Context) {
	if !w.ev.HasSubscribers(TopicNetwork) {
		w.mu.Lock()
		w.last = ""
		w.mu.Unlock()
		return
	}
	m, err := w.svc.Map(ctx)
	if err != nil {
		return
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	sum := sha256.Sum256(raw)
	rev := hex.EncodeToString(sum[:6])
	w.mu.Lock()
	prev := w.last
	w.last = rev
	w.mu.Unlock()
	if prev != "" && prev != rev {
		w.ev.Publish(TopicNetwork, EventNetworkChanged, NetworkChangedEvent{Revision: rev})
	}
}
