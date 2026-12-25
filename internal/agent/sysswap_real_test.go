package agent

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real tools, gated: PI_SWAP_REAL=1 inside a privileged container where /var/lib is a loop-mounted ext4 (overlay
// does not hold swap files). It makes a swap file with fallocate, mkswap and swapon, then lets the roll back take
// it away, and does the same by hand a second time to show the undo is safe to run twice.
func TestRealASwapFileIsMadeAndRolledBack(t *testing.T) {
	if os.Getenv("PI_SWAP_REAL") != "1" {
		t.Skip("set PI_SWAP_REAL=1 in a privileged container with an ext4 /var/lib to run this")
	}
	e := realSysEnv()
	req := swapReq("create_file", 64)
	p, err := swapChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)
	c := newChanges(t)
	st, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, swapChange{}.verify(context.Background(), e, req))
	assert.True(t, swapActive(e), "the real kernel lists it")
	view := collectSwap(context.Background(), e)
	var found bool
	for _, d := range view.Devices {
		if d.Ours {
			found = true
			assert.EqualValues(t, 65532, d.SizeKb, "64 MB less the swap header")
		}
	}
	assert.True(t, found)
	fi, err := os.Stat(swapFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	require.Eventually(t, func() bool { g, _ := c.get(e, st.ChangeId); return g != nil && g.State == changeReverted }, 20*time.Second, 100*time.Millisecond)
	assert.False(t, swapActive(e))
	_, err = os.Stat(swapFile)
	assert.True(t, os.IsNotExist(err))
	// Run the whole thing again: a rolled back change leaves nothing in the way of the next one.
	_, err = c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	rm := swapReq("remove_file", 0)
	_, err = newChanges(t).apply(context.Background(), e, rm, 1)
	require.NoError(t, err)
	assert.False(t, swapActive(e))
}
