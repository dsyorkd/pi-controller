package replicated

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two of three nodes are lost for good. The survivor is made a group of one,
// keeps what the fleet had agreed, and accepts writes again.
func TestTheSurvivorOfALostMajorityCanBeRecovered(t *testing.T) {
	a, b, c := threeNodes(t)
	leader := waitLeader(t, a, b, c)
	mustApply(t, leader, Command{Type: CmdSetSetting, Key: "kept", Value: "yes"})
	survivor := a
	for _, m := range []*member{a, b, c} {
		m := m
		require.Eventually(t, func() bool { v, ok := m.setting("kept"); return ok && v == "yes" }, 10*time.Second, 50*time.Millisecond)
	}

	// everything stops; b and c never come back
	for _, m := range []*member{a, b, c} {
		require.NoError(t, m.node.Close())
	}
	raftDir := filepath.Join(survivor.dir, "raft")
	require.NoError(t, Recover(raftDir, survivor.id, survivor.addr, survivor.store))

	n, err := Start(Config{ID: survivor.id, Addr: survivor.addr, Listener: takeRaft(t, survivor.addr), DataDir: raftDir, Store: survivor.store, Fast: true, PlaintextForTests: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	survivor.node = n

	waitLeader(t, survivor)
	v, ok := survivor.setting("kept")
	require.True(t, ok)
	assert.Equal(t, "yes", v, "what the fleet agreed is still there")
	require.NoError(t, n.Apply(Command{Type: CmdSetSetting, Key: "after", Value: "recovery"}, 5*time.Second), "writes work again with no other node")
	require.Eventually(t, n.CaughtUp, 10*time.Second, 50*time.Millisecond, "and it is not held back by the readiness check")

	f := n.r.GetConfiguration()
	require.NoError(t, f.Error())
	assert.Len(t, f.Configuration().Servers, 1)
}

func TestRecoverRefusesWhileTheControllerIsRunning(t *testing.T) {
	old := recoverLockWait
	recoverLockWait = 300 * time.Millisecond
	t.Cleanup(func() { recoverLockWait = old })
	m := newMember(t, "solo", reserve(t), true)
	waitLeader(t, m)
	err := Recover(filepath.Join(m.dir, "raft"), m.id, m.addr, m.store)
	assert.ErrorContains(t, err, "still running")
}

func TestRecoverNeedsExistingRaftState(t *testing.T) {
	m := newMember(t, "solo", reserve(t), true)
	dir := t.TempDir()
	err := Recover(dir, m.id, m.addr, m.store)
	assert.ErrorContains(t, err, "no Raft state")
	_, statErr := os.Stat(filepath.Join(dir, "raft.db"))
	assert.True(t, os.IsNotExist(statErr), "looking for state creates none")
}
