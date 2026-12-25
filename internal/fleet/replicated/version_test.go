package replicated

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingStore struct{ applied []Command }

func (s *recordingStore) Apply(c Command) error     { s.applied = append(s.applied, c); return nil }
func (s *recordingStore) Snapshot() ([]byte, error) { return []byte("{}"), nil }
func (s *recordingStore) Restore([]byte) error      { return nil }

func logOf(t *testing.T, idx uint64, c Command) *raft.Log {
	t.Helper()
	b, err := json.Marshal(c)
	require.NoError(t, err)
	return &raft.Log{Index: idx, Data: b}
}

// A node that meets a command from a newer version stops applying the log
// instead of applying the part of it that it understands.
func TestACommandFromANewerVersionHaltsTheNodeAndAppliesNothing(t *testing.T) {
	st := &recordingStore{}
	f := &fsm{store: st}

	require.Nil(t, f.Apply(logOf(t, 1, Command{V: CommandVersion, Type: CmdSetSetting, Key: "a", Value: "1"})))
	require.Len(t, st.applied, 1)
	require.Nil(t, f.Apply(logOf(t, 2, Command{Type: CmdSetSetting, Key: "old", Value: "1"})), "a command from before versions existed still applies")

	resp := f.Apply(logOf(t, 3, Command{V: CommandVersion + 1, Type: CmdTokenUse, Key: "hash"}))
	err, ok := resp.(error)
	require.True(t, ok)
	assert.Contains(t, err.Error(), "newer version")
	assert.Contains(t, err.Error(), "Upgrade this node")
	assert.NotNil(t, f.haltErr.Load())
	select {
	case <-f.haltChan():
	default:
		t.Fatal("halt was not signalled")
	}
	applied := len(st.applied)

	// Nothing after it is applied either, and no snapshot is taken.
	assert.NotNil(t, f.Apply(logOf(t, 4, Command{V: CommandVersion, Type: CmdSetSetting, Key: "later", Value: "1"})))
	assert.Len(t, st.applied, applied)
	_, serr := f.Snapshot()
	assert.Error(t, serr)
	assert.Equal(t, uint64(2), f.applied.Load(), "the entry it could not apply is not counted as applied")
}

func TestProposedCommandsCarryTheVersion(t *testing.T) {
	b, err := json.Marshal(Command{V: CommandVersion, Type: CmdSetSetting})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"v":1`)
}

func TestACommandProposedByANodeIsStampedInTheLog(t *testing.T) {
	a := newMember(t, "pi-03", addr(19010), true)
	waitLeader(t, a)
	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 2*time.Second))
	var c Command
	require.NoError(t, json.Unmarshal(lastCommandLog(t, a).Data, &c))
	assert.Equal(t, CommandVersion, c.V)
	assert.NoError(t, a.node.HaltReason())
}

type restoreStore struct {
	recordingStore
	restored int
}

func (s *restoreStore) Restore([]byte) error { s.restored++; return nil }

func TestASnapshotFromANewerVersionHaltsTheNodeAndWritesNothing(t *testing.T) {
	st := &restoreStore{}
	f := &fsm{store: st}

	err := f.Restore(io.NopCloser(strings.NewReader(`{"settings":{},"_version":2}`)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "newer version")
	assert.Zero(t, st.restored, "nothing was restored")
	assert.NotNil(t, f.haltErr.Load())
	// Stopped for good: a later, ordinary snapshot is not restored either.
	assert.Error(t, f.Restore(io.NopCloser(strings.NewReader(`{"settings":{}}`))))
	assert.Zero(t, st.restored)
}

func TestSnapshotsAreStampedAndOlderOnesStillRestore(t *testing.T) {
	st := &restoreStore{}
	f := &fsm{store: st}
	require.NoError(t, f.Restore(io.NopCloser(strings.NewReader(`{"settings":{}}`))), "no stamp counts as version 0")
	require.NoError(t, f.Restore(io.NopCloser(strings.NewReader(`{"settings":{},"_version":1}`))))
	assert.Equal(t, 2, st.restored)

	a := newMember(t, "pi-03", addr(19020), true)
	b, err := a.store.Snapshot()
	require.NoError(t, err)
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &got))
	assert.JSONEq(t, `1`, string(got["_version"]))
}

func TestAnUnknownOutcomeIsNeverForwardedOrRetried(t *testing.T) {
	var nl ErrNotLeader
	assert.False(t, errors.As(ErrOutcomeUnknown, &nl), "it is not a not-leader error, so ApplyOrForward does not forward it")
	assert.ErrorIs(t, encodeError(ErrOutcomeUnknown).err(), ErrOutcomeUnknown, "it survives the trip over the forward port")
}

// A leader that loses its majority while a write is in flight cannot say whether the write committed, and says so
// instead of reporting not-leader. The leader here waits long enough before giving up that the write is certainly sent
// first: with the short timeouts of the other tests it could step down before the write was sent (see the next test).
func TestALeaderThatLosesLeadershipMidWriteReportsAnUnknownOutcome(t *testing.T) {
	long := func(c *Config) { c.LeaseForTests = 3 * time.Second }
	a := newMemberCfg(t, "pi-03", addr(19030), true, long)
	waitLeader(t, a)
	// The followers wait as long as the leader, or they would call elections between its slow heartbeats.
	b := newMemberCfg(t, "pi-04", addr(19032), false, long)
	c := newMemberCfg(t, "pi-05", addr(19034), false, long)
	require.NoError(t, a.node.AddVoter(b.id, b.addr))
	require.NoError(t, a.node.AddVoter(c.id, c.addr))

	require.NoError(t, b.node.Close())
	require.NoError(t, c.node.Close())
	done := make(chan error, 1)
	go func() { done <- a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 30*time.Second) }()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, ErrOutcomeUnknown)
	case <-time.After(40 * time.Second):
		t.Fatal("the write never returned")
	}
}

// A leader that has already stepped down when the write arrives says "no leader", and then nothing was sent: the log
// has not grown, so a caller may safely try again. Raft answers not-leader only for writes it never took into its log;
// one it had taken in ends with ErrLeadershipLost, which is the unknown outcome above.
func TestAWriteRefusedForWantOfALeaderWasNeverSent(t *testing.T) {
	a := newMember(t, "pi-03", addr(19036), true)
	waitLeader(t, a)
	b := newMember(t, "pi-04", addr(19038), false)
	c := newMember(t, "pi-05", addr(19040), false)
	require.NoError(t, a.node.AddVoter(b.id, b.addr))
	require.NoError(t, a.node.AddVoter(c.id, c.addr))
	require.NoError(t, b.node.Close())
	require.NoError(t, c.node.Close())
	require.Eventually(t, func() bool { return a.node.r.State() != raft.Leader }, 20*time.Second, 10*time.Millisecond, "the leader steps down without a majority")

	before := a.node.r.LastIndex()
	err := a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 5*time.Second)
	var nl ErrNotLeader
	require.ErrorAs(t, err, &nl)
	assert.NotErrorIs(t, err, ErrOutcomeUnknown)
	assert.Equal(t, before, a.node.r.LastIndex(), "nothing was written to the log")
}
