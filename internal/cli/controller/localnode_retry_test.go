package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

func TestRetryLocalNode(t *testing.T) {
	log := logger.Default()
	t.Run("registers once the fleet has a leader and stops the agent on shutdown", func(t *testing.T) {
		var calls, stops int32
		stop := retryLocalNode(context.Background(), func() (func(), error) {
			if atomic.AddInt32(&calls, 1) < 3 {
				return nil, errors.Join(errors.New("register local node"), replicated.ErrNotLeader{})
			}
			return func() { atomic.AddInt32(&stops, 1) }, nil
		}, time.Millisecond, log)
		require.Eventually(t, func() bool { return atomic.LoadInt32(&calls) >= 3 }, 5*time.Second, time.Millisecond)
		stop()
		assert.EqualValues(t, 3, atomic.LoadInt32(&calls))
		assert.EqualValues(t, 1, atomic.LoadInt32(&stops), "the agent is stopped exactly once")
		stop()
		assert.EqualValues(t, 1, atomic.LoadInt32(&stops))
	})
	t.Run("stopping while it waits ends the retry", func(t *testing.T) {
		var calls int32
		stop := retryLocalNode(context.Background(), func() (func(), error) {
			atomic.AddInt32(&calls, 1)
			return nil, replicated.ErrNotLeader{}
		}, time.Millisecond, log)
		require.Eventually(t, func() bool { return atomic.LoadInt32(&calls) >= 2 }, 5*time.Second, time.Millisecond)
		stop()
		after := atomic.LoadInt32(&calls)
		time.Sleep(30 * time.Millisecond)
		assert.Equal(t, after, atomic.LoadInt32(&calls), "no more tries after stop")
	})
	t.Run("a known leader or another error is not retried", func(t *testing.T) {
		for _, err := range []error{replicated.ErrNotLeader{Leader: "10.0.0.1:7947"}, errors.New("disk full")} {
			var calls int32
			e := err
			stop := retryLocalNode(context.Background(), func() (func(), error) {
				atomic.AddInt32(&calls, 1)
				return nil, e
			}, time.Millisecond, log)
			time.Sleep(30 * time.Millisecond)
			stop()
			assert.EqualValues(t, 1, atomic.LoadInt32(&calls), "%v", e)
		}
	})
}

func TestRecoveredMessageNamesTheNodeID(t *testing.T) {
	msg := recoveredMessage("pi-b", "/var/lib/pi/backups/x.db")
	assert.Contains(t, msg, `id "pi-b"`)
	assert.Contains(t, msg, "same node")
	assert.Contains(t, msg, "/var/lib/pi/backups/x.db")
}
