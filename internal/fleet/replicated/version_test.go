package replicated

import (
	"encoding/json"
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
