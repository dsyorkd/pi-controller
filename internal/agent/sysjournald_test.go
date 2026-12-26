package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func journaldReq(mb, days int32) *pb.SystemChange {
	return &pb.SystemChange{Kind: "journald", JournaldAction: "set_limits", JournaldMaxUseMb: mb, JournaldMaxAgeDays: days, AckRisk: true}
}

// journaldNode is a node with systemd and a journal that takes 300 MB.
func journaldNode(t *testing.T) *changeEnv {
	t.Helper()
	ce := newChangeEnv(t, "journalctl")
	inner := ce.run
	ce.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		switch key {
		case "journalctl --disk-usage":
			return []byte("Archived and active journals take up 300.0M in the file system.\n"), nil
		case "systemctl is-active systemd-journald":
			return []byte("active\n"), nil
		}
		return inner(ctx, name, args...)
	}
	writeFile(t, ce.fs.root, "etc/systemd/journald.conf", "[Journal]\n#Storage=auto\n")
	writeFile(t, ce.fs.root, "var/log/journal/.keep", "")
	return ce
}

func restarts(ce *changeEnv) int {
	n := 0
	for _, c := range ce.commands() {
		if c == "systemctl restart systemd-journald" {
			n++
		}
	}
	return n
}

func TestJournaldRequestsAreChecked(t *testing.T) {
	ce := journaldNode(t)
	for _, c := range []*pb.SystemChange{
		{Kind: "journald", JournaldAction: "other"},
		journaldReq(0, 0), journaldReq(8, 0), journaldReq(-5, 0), journaldReq(2000000, 0), journaldReq(100, -1), journaldReq(100, 4000),
	} {
		_, err := journaldChange{}.plan(context.Background(), ce.sysEnv, c)
		assert.Error(t, err, c.String())
	}
	assert.Zero(t, restarts(ce), "nothing is run")
}

func TestJournaldPlanWarnsAboutEntriesItDeletesAndNeedsTheTick(t *testing.T) {
	ce := journaldNode(t)
	req := journaldReq(100, 7)
	req.AckRisk = false
	p, err := journaldChange{}.plan(context.Background(), ce.sysEnv, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.True(t, p.NeedsAck)
	w := strings.Join(p.Warnings, " ")
	assert.Contains(t, w, "about 200 MB of the oldest entries")
	assert.Contains(t, w, "older than 7 days")
	assert.Contains(t, w, "tick the box")
	assert.Contains(t, p.Before, "300 MB")
	assert.Zero(t, restarts(ce), "a plan restarts nothing")
	_, statErr := os.Stat(ce.fs.path(journaldDropin))
	assert.True(t, os.IsNotExist(statErr))
	_, err = newChanges(t).apply(context.Background(), ce.sysEnv, req, 60)
	assert.Error(t, err, "applying without the tick is refused")
}

func TestJournaldLimitsAreWrittenToOurOwnFileAndRestartedOnce(t *testing.T) {
	ce := journaldNode(t)
	c := newChanges(t)
	req := journaldReq(512, 30)
	st, err := c.apply(context.Background(), ce.sysEnv, req, 60)
	require.NoError(t, err)
	b, err := os.ReadFile(ce.fs.path(journaldDropin))
	require.NoError(t, err)
	assert.Equal(t, "# Written by Pi Controller. Remove the limits from the node page to delete this file.\n[Journal]\nSystemMaxUse=512M\nRuntimeMaxUse=512M\nMaxRetentionSec=30day\n", string(b))
	assert.Equal(t, 1, restarts(ce))
	require.NoError(t, journaldChange{}.verify(context.Background(), ce.sysEnv, req))
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	b, _ = os.ReadFile(ce.fs.path("/etc/systemd/journald.conf"))
	assert.Equal(t, "[Journal]\n#Storage=auto\n", string(b), "the distribution's own file is not touched")
	info := collectJournalInfo(context.Background(), ce.sysEnv)
	assert.True(t, info.Ours && info.Persistent && info.CanChange)
	assert.Equal(t, int32(512), info.MaxUseMb)
	assert.Equal(t, int32(30), info.MaxAgeDays)
	assert.Equal(t, int64(300)<<20, info.DiskBytes)
	// the same limits again
	p, _ := journaldChange{}.plan(context.Background(), ce.sysEnv, req)
	assert.Contains(t, p.Refused, "already set")
}

func TestAnUnconfirmedJournaldChangeIsPutBackAndRestartedAgain(t *testing.T) {
	ce := journaldNode(t)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), ce.sysEnv, journaldReq(100, 0), 1)
	require.NoError(t, err)
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, statErr := os.Stat(ce.fs.path(journaldDropin))
	assert.True(t, os.IsNotExist(statErr), "our file is gone again")
	assert.Equal(t, 2, restarts(ce), "restarted once to read the limits and once to read them gone")
}

func TestJournaldClearRemovesOnlyOurFileAndRollsBackToIt(t *testing.T) {
	ce := journaldNode(t)
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, journaldReq(256, 0), 60)
	require.NoError(t, err)
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	clear := &pb.SystemChange{Kind: "journald", JournaldAction: "clear_limits"}
	ch, err := c.apply(context.Background(), ce.sysEnv, clear, 1)
	require.NoError(t, err)
	_, statErr := os.Stat(ce.fs.path(journaldDropin))
	assert.True(t, os.IsNotExist(statErr))
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	w, ok := journaldOurs(ce.sysEnv)
	assert.True(t, ok, "an unconfirmed clear puts the limits back")
	assert.Equal(t, int32(256), w.maxMB)
	p, _ := journaldChange{}.plan(context.Background(), ce.sysEnv, clear)
	assert.Empty(t, p.Refused)
}

func TestJournaldRefusals(t *testing.T) {
	ctx := context.Background()
	ce := journaldNode(t)
	p, _ := journaldChange{}.plan(ctx, ce.sysEnv, &pb.SystemChange{Kind: "journald", JournaldAction: "clear_limits"})
	assert.Contains(t, p.Refused, "no journal limits were set from here")

	// a file of ours that is not ours is left alone
	writeFile(t, ce.fs.root, "etc/systemd/journald.conf.d/60-pictl.conf", "[Journal]\nSystemMaxUse=1G\n")
	p, _ = journaldChange{}.plan(ctx, ce.sysEnv, journaldReq(100, 0))
	assert.Contains(t, p.Refused, "was not written from here")
	p, _ = journaldChange{}.plan(ctx, ce.sysEnv, &pb.SystemChange{Kind: "journald", JournaldAction: "clear_limits"})
	assert.Contains(t, p.Refused, "not removed from here")
	require.NoError(t, os.Remove(ce.fs.path(journaldDropin)))

	// a later drop-in would override ours; an earlier one or the main file is only mentioned
	writeFile(t, ce.fs.root, "etc/systemd/journald.conf.d/90-site.conf", "[Journal]\nSystemMaxUse=2G\n")
	p, _ = journaldChange{}.plan(ctx, ce.sysEnv, journaldReq(100, 0))
	assert.Contains(t, p.Refused, "90-site.conf")
	require.NoError(t, os.Remove(ce.fs.path("/etc/systemd/journald.conf.d/90-site.conf")))
	writeFile(t, ce.fs.root, "etc/systemd/journald.conf.d/10-site.conf", "[Journal]\nMaxRetentionSec=1month\n")
	p, _ = journaldChange{}.plan(ctx, ce.sysEnv, journaldReq(100, 0))
	assert.Empty(t, p.Refused)
	assert.Contains(t, strings.Join(p.Warnings, " "), "10-site.conf")

	// no systemd journal at all
	bare := fakeEnv(t, nil, nil)
	p, _ = journaldChange{}.plan(ctx, bare, journaldReq(100, 0))
	assert.Contains(t, p.Refused, "no systemd journal")
}

func TestAJournalKeptInMemoryIsSaid(t *testing.T) {
	ce := journaldNode(t)
	require.NoError(t, os.RemoveAll(ce.fs.path("/var/log/journal")))
	p, _ := journaldChange{}.plan(context.Background(), ce.sysEnv, journaldReq(100, 0))
	assert.Contains(t, strings.Join(p.Warnings, " "), "in memory")
	assert.False(t, collectJournalInfo(context.Background(), ce.sysEnv).Persistent)
}
