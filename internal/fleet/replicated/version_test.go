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
	last, err := a.node.logs.LastIndex()
	require.NoError(t, err)
	var l raft.Log
	require.NoError(t, a.node.logs.GetLog(last, &l))
	var c Command
	require.NoError(t, json.Unmarshal(l.Data, &c))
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

// A leader that loses its majority while a write is in flight cannot say
// whether the write committed, and says so instead of reporting not-leader.
func TestALeaderThatLosesLeadershipMidWriteReportsAnUnknownOutcome(t *testing.T) {
	a := newMember(t, "pi-03", addr(19030), true)
	waitLeader(t, a)
	b := newMember(t, "pi-04", addr(19032), false)
	c := newMember(t, "pi-05", addr(19034), false)
	require.NoError(t, a.node.AddVoter(b.id, b.addr))
	require.NoError(t, a.node.AddVoter(c.id, c.addr))

	require.NoError(t, b.node.Close())
	require.NoError(t, c.node.Close())
	done := make(chan error, 1)
	go func() { done <- a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 20*time.Second) }()
	select {
	case err := <-done:
		// With both followers gone the leader may already have stepped down when the write is sent. Then nothing was
		// sent and "no leader" is the right answer; only a write that was in flight has an unknown outcome.
		if !errors.Is(err, ErrOutcomeUnknown) {
			assert.ErrorContains(t, err, "no leader is elected")
		}
	case <-time.After(25 * time.Second):
		t.Fatal("the write never returned")
	}
}
