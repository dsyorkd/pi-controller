package services

import (
	"sync"
	"time"
)

// Notify reports what a background retry is doing, at level "info", "warn" or
// "error". A nil Notify says nothing.
type Notify func(level, msg string)

func (n Notify) say(level, msg string) {
	if n != nil {
		n(level, msg)
	}
}

// stopper ends background retries when the service shuts down. The zero value is
// ready to use.
type stopper struct {
	once sync.Once
	mu   sync.Mutex
	ch   chan struct{}
}

func (s *stopper) c() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

// Stop ends every retry started with retry. It is safe to call twice.
func (s *stopper) Stop() { s.once.Do(func() { close(s.c()) }) }

// retry runs try every `every` in the background until it returns true, the
// stopper stops it, or `limit` has passed. done is told how it ended: "done",
// "stopped" or "gave up".
func (s *stopper) retry(every, limit time.Duration, try func() bool, done func(outcome string)) {
	stop := s.c()
	go func() {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			select {
			case <-stop:
				done("stopped")
				return
			case <-time.After(every):
			}
			if try() {
				done("done")
				return
			}
		}
		done("gave up")
	}()
}
