package replicated

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
)

// reported is what members told the leader they understand, as gossip would.
type reported struct {
	mu sync.Mutex
	v  map[string]int
}

func (r *reported) set(id string, v int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.v == nil {
		r.v = map[string]int{}
	}
	r.v[id] = v
}

func (r *reported) source() VersionSource {
	return func(id string) (int, bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		v, ok := r.v[id]
		return v, ok
	}
}

// allBuildsKnowFormat2 makes the test nodes behave like builds that could write format 2.
func allBuildsKnowFormat2(ms ...*member) {
	for _, m := range ms {
		m.node.fsm.version = 2
	}
}

func lastStamp(t *testing.T, m *member) int {
	t.Helper()
	last, err := m.node.logs.LastIndex()
	require.NoError(t, err)
	var l raft.Log
	require.NoError(t, m.node.logs.GetLog(last, &l))
	var c Command
	require.NoError(t, json.Unmarshal(l.Data, &c))
	return c.V
}

func TestTheFleetWritesOnlyWhatEveryMemberHasReported(t *testing.T) {
	a, b, c := threeNodes(t, 19040)
	allBuildsKnowFormat2(a, b, c)
	leader := waitLeader(t, a, b, c)
	rep := &reported{}
	leader.node.SetVersionSource(rep.source())

	// Nobody has reported: format 1, and a change that needs 2 is refused.
	assert.Equal(t, 1, leader.node.EffectiveVersion())
	require.NoError(t, leader.node.Apply(Command{Type: CmdSetSetting, Key: "k1", Value: "v"}, 2*time.Second))
	assert.Equal(t, 1, lastStamp(t, leader))
	err := leader.node.Apply(Command{Type: CmdSetSetting, Key: "k2", Value: "v", Need: 2}, 2*time.Second)
	var notReady ErrVersionNotReady
	require.True(t, errors.As(err, &notReady), "got %v", err)
	assert.Equal(t, 2, notReady.Need)
	assert.Equal(t, 1, notReady.Have)
	_, ok := leader.setting("k2")
	assert.False(t, ok, "a refused change was not written")

	// Two of three members report 2; the third is unknown, so the fleet stays at 1.
	rep.set(a.id, 2)
	rep.set(b.id, 2)
	assert.Equal(t, 1, leader.node.EffectiveVersion())

	// Once every member has reported 2, the stamp and the gate both move up.
	rep.set(c.id, 2)
	assert.Equal(t, 2, leader.node.EffectiveVersion())
	require.NoError(t, leader.node.Apply(Command{Type: CmdSetSetting, Key: "k3", Value: "v", Need: 2}, 2*time.Second))
	assert.Equal(t, 2, lastStamp(t, leader))

	// A member that falls back to 1 (an older build is put on it) lowers it again.
	rep.set(c.id, 1)
	assert.Equal(t, 1, leader.node.EffectiveVersion())
}

func TestANodeThatCannotReadTheLogIsNotAdmitted(t *testing.T) {
	a := newMember(t, "pi-03", addr(19050), true)
	waitLeader(t, a)
	rep := &reported{}
	rep.set(a.id, 2)
	a.node.SetVersionSource(rep.source())
	b := newMember(t, "pi-04", addr(19051), false)

	// While the fleet has only written format 1, anyone may join.
	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "k", Value: "v"}, 2*time.Second))
	assert.NoError(t, a.node.checkCanJoin(b.id))

	// The fleet's build now understands format 2, and format 2 gets written.
	allBuildsKnowFormat2(a)
	// Now a node that is behind, or that has not reported, is refused.
	require.NoError(t, a.node.Apply(Command{Type: CmdSetSetting, Key: "new", Value: "v", Need: 2}, 2*time.Second))
	assert.Equal(t, 2, a.node.highWater())
	err := a.node.AddVoter(b.id, b.addr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already uses format 2")
	assert.Error(t, a.node.AddNonvoter(b.id, b.addr))

	rep.set(b.id, 1)
	assert.Error(t, a.node.checkCanJoin(b.id), "a node on format 1 is behind")
	rep.set(b.id, 2)
	assert.NoError(t, a.node.AddVoter(b.id, b.addr), "a node that understands format 2 joins")
}

func TestASnapshotCarriesTheNewestFormatActuallyWritten(t *testing.T) {
	st := &versionedStore{}
	f := &fsm{store: st, version: 2}

	// Nothing newer than format 1 was applied, so an older node can still restore it.
	snap, err := f.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, 1, snapshotFormat(t, snap))

	// Once format 2 is in the log, the snapshot says so.
	require.Nil(t, f.Apply(logOf(t, 1, Command{V: 2, Type: CmdSetSetting, Key: "a", Value: "1"})))
	snap, err = f.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, 2, snapshotFormat(t, snap))

	// A node restoring a format-2 snapshot knows the fleet is at 2.
	g := &fsm{store: st, version: 2}
	require.NoError(t, g.Restore(io.NopCloser(bytes.NewReader(snap.(snapshot)))))
	assert.Equal(t, int32(2), g.maxSeen.Load())

	// A node that only understands format 1 refuses it and stops.
	old := &fsm{store: st}
	assert.Error(t, old.Restore(io.NopCloser(bytes.NewReader(snap.(snapshot)))))
}

type versionedStore struct{}

func (versionedStore) Apply(Command) error       { return nil }
func (versionedStore) Snapshot() ([]byte, error) { return []byte(`{"_version":1,"part":"x"}`), nil }
func (versionedStore) Restore([]byte) error      { return nil }

func snapshotFormat(t *testing.T, s raft.FSMSnapshot) int {
	t.Helper()
	var m struct {
		V int `json:"_version"`
	}
	require.NoError(t, json.Unmarshal(s.(snapshot), &m))
	return m.V
}

// A write that starts on a follower is checked by the leader too: the format it
// needs travels with it, and the refusal comes back as the same typed error.
func TestAWriteFromAFollowerNeedingANewerFormatIsRefused(t *testing.T) {
	fleetCA, err := ca.New(t.TempDir(), "test fleet")
	require.NoError(t, err)
	root := fleetCA.CACertPEM()
	var members []*member
	for i, boot := range []bool{true, false} {
		id := "pi-0" + strconv.Itoa(i+3)
		tc := nodeTLS(t, fleetCA, root, id)
		m := newTLSMember(t, id, addr(19070+i*10), boot, tc)
		fwd, ferr := ForwardAddr(m.addr)
		require.NoError(t, ferr)
		stop, ferr := m.node.ServeForward(fwd, tc)
		require.NoError(t, ferr)
		t.Cleanup(stop)
		if boot {
			waitLeader(t, m)
		} else {
			require.NoError(t, members[0].node.AddVoter(m.id, m.addr))
		}
		members = append(members, m)
	}
	leader, follower := members[0], members[1]
	require.Eventually(t, func() bool { return follower.node.Leader() == leader.addr }, 5*time.Second, 20*time.Millisecond)
	allBuildsKnowFormat2(leader, follower)
	rep := &reported{}
	rep.set(leader.id, 2)
	leader.node.SetVersionSource(rep.source())

	err = follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "needs2", Value: "v", Need: 2}, 5*time.Second)
	var notReady ErrVersionNotReady
	require.True(t, errors.As(err, &notReady), "got %v", err)
	assert.Equal(t, 2, notReady.Need)
	assert.Equal(t, 1, notReady.Have, "the follower has not reported 2")
	_, ok := leader.setting("needs2")
	assert.False(t, ok, "a refused change was not written")

	// Once the follower reports 2, the same write goes through, and the log
	// stores the format used, not the format the change asked for.
	rep.set(follower.id, 2)
	require.NoError(t, follower.node.ApplyOrForward(Command{Type: CmdSetSetting, Key: "needs2", Value: "v", Need: 2}, 5*time.Second))
	assert.Equal(t, 2, lastStamp(t, leader))
	assert.NotContains(t, lastLogJSON(t, leader), `"need"`)
}

func lastLogJSON(t *testing.T, m *member) string {
	t.Helper()
	last, err := m.node.logs.LastIndex()
	require.NoError(t, err)
	var l raft.Log
	require.NoError(t, m.node.logs.GetLog(last, &l))
	return string(l.Data)
}
