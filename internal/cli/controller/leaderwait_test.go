package controller

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

func TestRetryWithoutLeader(t *testing.T) {
	t.Run("waits until a leader is known", func(t *testing.T) {
		calls := 0
		err := retryWithoutLeader(time.Second, time.Millisecond, func() error {
			calls++
			if calls < 3 {
				return fmt.Errorf("share: %w", replicated.ErrNotLeader{})
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 3, calls)
	})
	t.Run("gives up after the wait", func(t *testing.T) {
		err := retryWithoutLeader(20*time.Millisecond, 5*time.Millisecond, func() error { return replicated.ErrNotLeader{} })
		assert.ErrorAs(t, err, &replicated.ErrNotLeader{})
	})
	t.Run("a known leader or another error is not retried", func(t *testing.T) {
		calls := 0
		err := retryWithoutLeader(time.Second, time.Millisecond, func() error {
			calls++
			return replicated.ErrNotLeader{Leader: "10.0.0.1:7947"}
		})
		assert.Error(t, err)
		other := errors.New("boom")
		assert.Equal(t, other, retryWithoutLeader(time.Second, time.Millisecond, func() error { calls++; return other }))
		assert.Equal(t, 2, calls)
	})
}
