package services

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func inv(n uint) *NodeSystemInventory { return &NodeSystemInventory{NodeID: n} }

func TestInventoryIsReusedForTheTTLThenReadAgain(t *testing.T) {
	c := newInventoryCache()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	var reads int32
	read := func(context.Context) (*NodeSystemInventory, error) { atomic.AddInt32(&reads, 1); return inv(1), nil }
	for i := 0; i < 3; i++ {
		_, err := c.get(context.Background(), 1, read)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, reads)
	now = now.Add(inventoryTTL + time.Second)
	_, err := c.get(context.Background(), 1, read)
	require.NoError(t, err)
	assert.EqualValues(t, 2, reads)
	_, err = c.get(context.Background(), 2, read) // another node has its own entry
	require.NoError(t, err)
	assert.EqualValues(t, 3, reads)
}

func TestForgetMakesTheNextReadAskTheNode(t *testing.T) {
	c := newInventoryCache()
	var reads int32
	read := func(context.Context) (*NodeSystemInventory, error) { atomic.AddInt32(&reads, 1); return inv(1), nil }
	_, _ = c.get(context.Background(), 1, read)
	c.forget(1)
	_, _ = c.get(context.Background(), 1, read)
	assert.EqualValues(t, 2, reads)
}

func TestAnErrorIsNotKept(t *testing.T) {
	c := newInventoryCache()
	var reads int32
	read := func(context.Context) (*NodeSystemInventory, error) {
		if atomic.AddInt32(&reads, 1) == 1 {
			return nil, errors.New("agent down")
		}
		return inv(1), nil
	}
	_, err := c.get(context.Background(), 1, read)
	require.Error(t, err)
	_, err = c.get(context.Background(), 1, read)
	require.NoError(t, err)
}

func TestCallersAtTheSameMomentShareOneRead(t *testing.T) {
	c := newInventoryCache()
	var reads int32
	release := make(chan struct{})
	read := func(context.Context) (*NodeSystemInventory, error) {
		atomic.AddInt32(&reads, 1)
		<-release
		return inv(1), nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := c.get(context.Background(), 1, read); assert.NoError(t, err) }()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	assert.EqualValues(t, 1, reads)
}

func TestAReadThatBeganBeforeAForgetIsNotStored(t *testing.T) {
	c := newInventoryCache()
	var reads int32
	started, release := make(chan struct{}), make(chan struct{})
	slow := func(context.Context) (*NodeSystemInventory, error) {
		atomic.AddInt32(&reads, 1)
		close(started)
		<-release
		return inv(1), nil
	}
	done := make(chan struct{})
	go func() { _, _ = c.get(context.Background(), 1, slow); close(done) }()
	<-started
	c.forget(1) // a change was made while the old read was running
	close(release)
	<-done
	fast := func(context.Context) (*NodeSystemInventory, error) { atomic.AddInt32(&reads, 1); return inv(1), nil }
	_, _ = c.get(context.Background(), 1, fast)
	assert.EqualValues(t, 2, reads, "the answer from before the change must not be served after it")
}
