package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// TestRealJournaldLimits sets the journal's limits on a machine that runs systemd, checks that journald itself
// reports them after the restart, and rolls the change back. Gated: PI_JOURNALD_REAL=1, in a throw-away
// container that runs systemd as its init (test/real/systemd-box.sh). It restarts journald, so never on a node
// you care about.
func TestRealJournaldLimits(t *testing.T) {
	if os.Getenv("PI_JOURNALD_REAL") != "1" {
		t.Skip("set PI_JOURNALD_REAL=1 in a container that runs systemd to run this")
	}
	ctx := context.Background()
	e := realSysEnv()
	require.True(t, systemdRunAvailable(), "systemd is not running here")
	// A persistent journal, so that the limit is the system one
	require.NoError(t, os.MkdirAll("/var/log/journal", 0o755))
	require.NoError(t, exec.Command("systemctl", "restart", journaldService).Run())
	t.Cleanup(func() {
		_ = os.Remove(journaldDropin)
		_ = exec.Command("systemctl", "restart", journaldService).Run()
	})

	// what journald says about its own size limit at its last start
	startedWith := func() string {
		out, _ := exec.Command("journalctl", "-u", journaldService, "-b", "--no-pager", "-o", "cat", "-n", "40").CombinedOutput()
		last := ""
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "Journal") && strings.Contains(l, "max ") {
				last = l
			}
		}
		return last
	}

	before := collectJournalInfo(ctx, e)
	t.Logf("before: %+v", before)

	c := newChanges(t)
	st, err := c.apply(ctx, e, journaldReq(64, 7), 5)
	require.NoError(t, err)
	require.NoError(t, journaldChange{}.verify(ctx, e, journaldReq(64, 7)))

	file, err := os.ReadFile(journaldDropin)
	require.NoError(t, err, "the limits are in our drop-in")
	t.Logf("drop-in:\n%s", file)
	assert.Contains(t, string(file), "SystemMaxUse=64M")
	assert.Contains(t, string(file), "MaxRetentionSec=7day")

	// journald itself reads the limit: its start-up line gives the maximum it is using
	require.Eventually(t, func() bool { return strings.Contains(startedWith(), "max 64.0M") }, 20*time.Second, 500*time.Millisecond,
		"journald reports max 64.0M; its last size line is %q", startedWith())
	show, _ := exec.Command("systemctl", "show", journaldService, "-p", "ActiveState").Output()
	assert.Contains(t, string(show), "ActiveState=active")

	// undo: the file goes, journald restarts, and the limit it reports is no longer ours
	c.mu.Lock()
	if tm := c.timers[st.ChangeId]; tm != nil {
		tm.Stop()
	}
	c.mu.Unlock()
	c.settleRevert(e, c.find(st.ChangeId), "test", changeReverted)
	_, err = os.Stat(journaldDropin)
	assert.True(t, os.IsNotExist(err), "the drop-in is removed by the undo")
	require.Eventually(t, func() bool { return !strings.Contains(startedWith(), "max 64.0M") }, 20*time.Second, 500*time.Millisecond,
		"journald is back to its own limit; its last size line is %q", startedWith())
	require.NoError(t, journaldChange{}.verify(ctx, e, &pb.SystemChange{Kind: "journald", JournaldAction: "clear_limits"}))
}
