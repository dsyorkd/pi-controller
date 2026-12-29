//go:build e2e

package e2e

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A port handed out is kept from every later call, and so is the second half of a pair, which Raft uses and nothing has
// bound yet.
func TestAPortAndTheSecondHalfOfAPairAreNeverHandedOutTwice(t *testing.T) {
	pairs := freePorts(t, 3, true)
	for _, p := range pairs {
		handedOut.Lock()
		held, heldNext := handedOut.ports[p], handedOut.ports[p+1]
		handedOut.Unlock()
		assert.True(t, held && heldNext, "port %d and %d are kept", p, p+1)
	}
	seen := map[int]bool{}
	for _, p := range append(freePorts(t, 50, false), freePorts(t, 50, false)...) {
		assert.False(t, seen[p], "port %d came out twice", p)
		seen[p] = true
	}
	for _, p := range pairs {
		assert.False(t, seen[p] || seen[p+1], "a pair's ports were handed out again")
	}
}
