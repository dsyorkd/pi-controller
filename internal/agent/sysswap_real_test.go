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
			// 64 MB less the swap header: mkswap keeps one page (4 kB on util-linux 2.39) or a little more (20 kB more on
			// Debian 12's 2.38), so the size is checked against a range
			assert.InDelta(t, 65532, d.SizeKb, 64, "64 MB less the swap header")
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
	// Run the whole thing again, keep it, then take it away and let that roll back: the file comes back, the
	// real kernel swaps on it again, and the fstab line is there.
	c2 := newChanges(t)
	st2, err := c2.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	_, err = c2.confirm(e, st2.ChangeId)
	require.NoError(t, err)
	rm := swapReq("remove_file", 0)
	c3 := newChanges(t)
	st3, err := c3.apply(context.Background(), e, rm, 1)
	require.NoError(t, err)
	assert.False(t, swapActive(e))
	_, err = os.Stat(swapFile)
	assert.True(t, os.IsNotExist(err))
	require.Eventually(t, func() bool { g, _ := c3.get(e, st3.ChangeId); return g != nil && g.State == changeReverted }, 20*time.Second, 100*time.Millisecond)
	assert.True(t, swapActive(e), "the removal was rolled back: the kernel swaps on the file again")
	fi, err = os.Stat(swapFile)
	require.NoError(t, err)
	assert.EqualValues(t, 64<<20, fi.Size())
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	b, _ := os.ReadFile(fstabFile)
	assert.Contains(t, string(b), swapFile+" none swap")
	// And taking it away for good leaves nothing.
	st4, err := newChanges(t).apply(context.Background(), e, rm, 1)
	require.NoError(t, err)
	_ = st4
	assert.False(t, swapActive(e))
}
