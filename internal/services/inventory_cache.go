package services

import (
	"context"
	"sync"
	"time"
)

// inventoryTTL is how long one node's inventory is reused. Reading it runs
// several programs on the node (lsblk, the package manager and others), and a
// node page asks again every time it is opened or re-focused, so on a Pi Zero
// the same answer would be worked out again and again. A change made through
// the API forgets the answer at once; a change made another way (a rollout,
// a package job finishing, someone at the keyboard) shows within this time.
const inventoryTTL = 20 * time.Second

// inventoryCache keeps the last inventory read of each node and lets callers
// who ask at the same moment share one read.
type inventoryCache struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[uint]*inventoryEntry
}

type inventoryEntry struct {
	at   time.Time
	val  *NodeSystemInventory
	done chan struct{} // closed when the read in flight ends; nil when none is
	err  error
	gen  int // raised by forget, so a read that began before it is not stored
}

func newInventoryCache() *inventoryCache {
	return &inventoryCache{now: time.Now, m: map[uint]*inventoryEntry{}}
}

// get returns a fresh stored inventory for the node, or the result of the one
// read in flight, or makes the read itself. An error is never stored.
func (c *inventoryCache) get(ctx context.Context, id uint, read func(context.Context) (*NodeSystemInventory, error)) (*NodeSystemInventory, error) {
	c.mu.Lock()
	e := c.m[id]
	if e == nil {
		e = &inventoryEntry{}
		c.m[id] = e
	}
	if e.val != nil && c.now().Sub(e.at) < inventoryTTL {
		v := e.val
		c.mu.Unlock()
		return v, nil
	}
	if e.done != nil {
		done := e.done
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c.mu.Lock()
		v, err := e.val, e.err
		fresh := v != nil && err == nil
		c.mu.Unlock()
		if fresh {
			return v, nil
		}
		if err != nil {
			return nil, err
		}
		return c.get(ctx, id, read)
	}
	done := make(chan struct{})
	e.done = done
	gen := e.gen
	c.mu.Unlock()

	// The read belongs to everyone waiting on it, so one caller leaving does not cancel it.
	v, err := read(context.WithoutCancel(ctx))

	c.mu.Lock()
	e.done, e.err = nil, err
	if err == nil && e.gen == gen {
		e.val, e.at = v, c.now()
	} else {
		e.val = nil
	}
	close(done)
	c.mu.Unlock()
	return v, err
}

// forget drops the stored inventory of a node, so the next read asks the node.
func (c *inventoryCache) forget(id uint) {
	c.mu.Lock()
	if e := c.m[id]; e != nil {
		e.val = nil
		e.gen++
	}
	c.mu.Unlock()
}
