package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func journalLine(ts int64, prio int, unit, ident, msg string) string {
	b, _ := json.Marshal(map[string]string{"__REALTIME_TIMESTAMP": strconv.FormatInt(ts, 10), "PRIORITY": strconv.Itoa(prio), "_SYSTEMD_UNIT": unit, "SYSLOG_IDENTIFIER": ident, "MESSAGE": msg})
	return string(b)
}

func logsEnv(t *testing.T, out string, runErr error) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{"journalctl"}, nil)
	var seen []string
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		seen = append(seen, name+" "+strings.Join(args, " "))
		return []byte(out), runErr
	}
	return e, &seen
}

func TestTheJournalIsFilteredByTheNodesOwnJournalctlAndTheTextHere(t *testing.T) {
	out := strings.Join([]string{
		journalLine(1798000000000000, 3, "ssh.service", "sshd", "Failed password for root"),
		journalLine(1798000001000000, 6, "ssh.service", "sshd", "Accepted publickey for pi"),
		journalLine(1798000002000000, 4, "", "kernel", "Out of memory: Killed process 42"),
		`{"__REALTIME_TIMESTAMP":"1798000003000000","PRIORITY":"6","MESSAGE":[1,2,3]}`,
		`{"__REALTIME_TIMESTAMP":"17980000040`,
	}, "\n")
	e, seen := logsEnv(t, out, nil)
	r, err := collectLogs(context.Background(), e, &pb.GetLogsRequest{Unit: "ssh.service", Priority: 4, Since: "6h", Boot: "current", Text: "FAILED", Lines: 50})
	require.NoError(t, err)
	require.Len(t, r.Entries, 1)
	assert.Equal(t, "Failed password for root", r.Entries[0].Message)
	assert.EqualValues(t, 1798000000000, r.Entries[0].TimeMs)
	assert.EqualValues(t, 3, r.Entries[0].Priority)
	assert.Equal(t, "ssh.service", r.Entries[0].Source)
	assert.EqualValues(t, 4, r.Scanned, "the cut-off last line is not an entry")
	require.Len(t, *seen, 1)
	assert.Equal(t, "journalctl --no-pager --output json --utc -n 5000 --since -6h --unit ssh.service --priority 4 --boot 0", (*seen)[0], "the text is matched here, never passed to the shell or to journalctl")

	all, err := collectLogs(context.Background(), e, &pb.GetLogsRequest{})
	require.NoError(t, err)
	require.Len(t, all.Entries, 4)
	assert.Equal(t, "(binary data)", all.Entries[3].Message)
	assert.Equal(t, "kernel", all.Entries[2].Source, "the program name when there is no unit")
}

func TestTheNewestLinesWinAndTheViewSaysWhenItWasCut(t *testing.T) {
	var ls []string
	for i := 0; i < 30; i++ {
		ls = append(ls, journalLine(int64(1798000000+i)*1_000_000, 6, "a.service", "a", fmt.Sprintf("line %d", i)))
	}
	e, seen := logsEnv(t, strings.Join(ls, "\n"), nil)
	r, err := collectLogs(context.Background(), e, &pb.GetLogsRequest{Lines: 5, Kernel: true, Boot: "previous", Priority: -1})
	require.NoError(t, err)
	require.Len(t, r.Entries, 5)
	assert.True(t, r.Truncated)
	assert.Equal(t, "line 25", r.Entries[0].Message)
	assert.Equal(t, "line 29", r.Entries[4].Message)
	assert.Contains(t, (*seen)[0], "--dmesg")
	assert.Contains(t, (*seen)[0], "--boot -1")
	assert.NotContains(t, (*seen)[0], "--priority")

	e, _ = logsEnv(t, strings.Join(ls[:3], "\n"), errOutputTruncated)
	r, err = collectLogs(context.Background(), e, &pb.GetLogsRequest{})
	require.NoError(t, err)
	assert.True(t, r.Truncated, "a read that hit the output limit is said to be cut")
}

func TestLogRequestsWithAnythingOddAreRefused(t *testing.T) {
	e, seen := logsEnv(t, "", nil)
	for name, req := range map[string]*pb.GetLogsRequest{
		"option as unit": {Unit: "--vacuum-size=1"},
		"space in unit":  {Unit: "a b"},
		"bad since":      {Since: "forever"},
		"bad boot":       {Boot: "-5"},
		"bad priority":   {Priority: 9},
		"many lines":     {Lines: 5000},
		"line break":     {Text: "a\nb"},
		"long text":      {Text: strings.Repeat("a", 101)},
	} {
		_, err := collectLogs(context.Background(), e, req)
		assert.Error(t, err, name)
	}
	assert.Empty(t, *seen, "nothing was run for any of them")
}

func TestJournalctlMissingOrFailingIsSaidPlainly(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	_, err := collectLogs(context.Background(), e, &pb.GetLogsRequest{})
	assert.Contains(t, fmt.Sprint(err), "not installed")
	e2, _ := logsEnv(t, "", errors.New("exit status 1"))
	_, err = collectLogs(context.Background(), e2, &pb.GetLogsRequest{})
	assert.Contains(t, fmt.Sprint(err), "could not read the journal")
}

func TestControlCharactersInALogMessageAreDropped(t *testing.T) {
	e, _ := logsEnv(t, journalLine(1798000000000000, 6, "x.service", "x", "a\x1b[31mred\x00\x07 text"), nil)
	r, err := collectLogs(context.Background(), e, &pb.GetLogsRequest{})
	require.NoError(t, err)
	assert.Equal(t, "a[31mred text", r.Entries[0].Message)
}

func TestAnEntrySourceIsItsServiceNotTheScopeItRanIn(t *testing.T) {
	for _, c := range []struct {
		unit, ident, want string
	}{
		{"ssh.service", "sshd", "ssh.service"},
		{"cron.service", "", "cron.service"},
		{"init.scope", "systemd", "systemd"},
		{"init.scope", "pictl-real", "pictl-real"},
		{"session-3.scope", "sudo", "sudo"},
		{"", "kernel", "kernel"},
		{"", "", ""},
		{"init.scope", "", "init.scope"},
	} {
		assert.Equal(t, c.want, journalSource(journalEntry{Unit: c.unit, Ident: c.ident}), "%s / %s", c.unit, c.ident)
	}
}
