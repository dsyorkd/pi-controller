package services

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/rollout"
)

type fakeMaintenance struct {
	mu      sync.Mutex
	started map[uint]time.Duration
	ended   []uint
}

func (f *fakeMaintenance) StartMaintenance(id uint, d time.Duration) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.started == nil {
		f.started = map[uint]time.Duration{}
	}
	f.started[id] = d
	return time.Now().Add(d), nil
}

func (f *fakeMaintenance) EndMaintenance(id uint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, id)
	return nil
}

func TestRolloutMaintenanceRenewsOnlyWhatARolloutStillNeeds(t *testing.T) {
	fx := newK3sFixture(t)
	ids := map[string]uint{}
	for i, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		n := fx.addNode(t, name, "10.0.1."+string(rune('1'+i)), "02:00:00:00:02:0"+string(rune('1'+i)))
		ids[name] = n.ID
	}
	st := NewRolloutStore(fx.db)
	ctl := &fakeMaintenance{}
	m := NewRolloutMaintenance(fx.db, ctl, st)

	// paused: a is drained (needs upgrade mode), b is already uncordoned, c was skipped
	paused := newRollout(t, "ro-paused", "a", "b", "c")
	require.NoError(t, st.Create(paused))
	paused.Status = rollout.StatusPaused
	paused.Nodes[0].Phase = rollout.PhaseDrained
	paused.Nodes[1].Phase = rollout.PhaseUncordoned
	paused.Nodes[2].Phase, paused.Nodes[2].Skipped = rollout.PhaseDrained, true
	require.NoError(t, st.Save(paused))

	// aborted: d was released by the abort, e has an unfinished rollback
	aborted := newRollout(t, "ro-aborted", "d", "e")
	require.NoError(t, st.Create(aborted))
	aborted.Status = rollout.StatusAborted
	aborted.Nodes[0].Phase, aborted.Nodes[0].Changed = rollout.PhaseRebooted, true
	aborted.Nodes[1].Phase, aborted.Nodes[1].Changed, aborted.Nodes[1].RollbackErr = rollout.PhaseRebooted, true, "agent unreachable"
	require.NoError(t, st.Save(aborted))

	// done: nothing; ready (never run): nothing
	done := newRollout(t, "ro-done", "f")
	require.NoError(t, st.Create(done))
	done.Status = rollout.StatusDone
	done.Nodes[0].Phase = rollout.PhaseDrained
	require.NoError(t, st.Save(done))
	require.NoError(t, st.Create(newRollout(t, "ro-ready", "g")))

	renewed, err := m.Renew(context.Background())
	require.NoError(t, err)
	sort.Strings(renewed)
	assert.Equal(t, []string{"a", "e"}, renewed)
	assert.Equal(t, rolloutUpgradeMode, ctl.started[ids["a"]])
	assert.Len(t, ctl.started, 2)
	assert.Greater(t, rolloutUpgradeMode, 2*RolloutRenewEvery, "a grant outlasts several renewals, so a missed one is not fatal")

	require.NoError(t, m.End("a"))
	assert.Equal(t, []uint{ids["a"]}, ctl.ended)
	assert.Error(t, m.Start("ghost"))
}

func TestRolloutMaintenanceKeepsGoingPastANodeItCannotRenew(t *testing.T) {
	fx := newK3sFixture(t)
	good := fx.addNode(t, "good", "10.0.2.1", "02:00:00:00:03:01")
	st := NewRolloutStore(fx.db)
	ctl := &fakeMaintenance{}
	m := NewRolloutMaintenance(fx.db, ctl, st)
	r := newRollout(t, "ro-1", "gone", "good")
	require.NoError(t, st.Create(r))
	r.Status = rollout.StatusPaused
	r.Nodes[0].Phase, r.Nodes[1].Phase = rollout.PhaseDrained, rollout.PhaseDrained
	require.NoError(t, st.Save(r))

	renewed, err := m.Renew(context.Background())
	require.Error(t, err, "a node that is not in the database is reported")
	assert.Equal(t, []string{"good"}, renewed)
	assert.Contains(t, ctl.started, good.ID)
}

func TestNeedsUpgradeModeFollowsTheNodesPhase(t *testing.T) {
	cases := []struct {
		name string
		ns   rollout.NodeState
		want bool
	}{
		{"new", rollout.NodeState{}, false},
		{"checked", rollout.NodeState{Phase: rollout.PhaseRestorePoint}, false},
		{"in upgrade mode", rollout.NodeState{Phase: rollout.PhaseMaintenance}, true},
		{"rebooted", rollout.NodeState{Phase: rollout.PhaseRebooted}, true},
		{"uncordoned", rollout.NodeState{Phase: rollout.PhaseUncordoned}, false},
		{"skipped", rollout.NodeState{Phase: rollout.PhaseDrained, Skipped: true}, false},
		{"rolled back", rollout.NodeState{Phase: rollout.PhaseDrained, RolledBack: true}, false},
		{"rollback unfinished", rollout.NodeState{Phase: rollout.PhaseUncordoned, RollbackActive: true}, true},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, c.ns.NeedsUpgradeMode(), c.name)
	}
}

// A finished update whose cluster-wide rollback has started keeps its nodes in upgrade mode while the rollback runs or
// sits failed, and lets go when it is done or cancelled: stopped servers and workers must not look gone for ten minutes.
func TestRolloutMaintenanceKeepsTheNodesOfAClusterRollbackInUpgradeMode(t *testing.T) {
	fx := newK3sFixture(t)
	ids := map[string]uint{}
	for i, name := range []string{"s1", "s2", "w1"} {
		ids[name] = fx.addNode(t, name, "10.0.4."+string(rune('1'+i)), "02:00:00:00:04:0"+string(rune('1'+i))).ID
	}
	st := NewRolloutStore(fx.db)
	ctl := &fakeMaintenance{}
	m := NewRolloutMaintenance(fx.db, ctl, st)
	r := newRollout(t, "ro-minor", "s1", "s2", "w1")
	require.NoError(t, st.Create(r))
	r.Status = rollout.StatusDone
	for i := range r.Nodes {
		r.Nodes[i].Changed, r.Nodes[i].Phase = true, rollout.PhaseUncordoned
		r.Nodes[i].RollbackActive = true // set when the cluster rollback starts
	}
	r.MinorBack = &rollout.MinorBack{Phase: rollout.MinorBackRunning, Restore: "s1", Servers: []string{"s1", "s2"}, Workers: []string{"w1"}}
	require.NoError(t, st.Save(r))

	for _, phase := range []string{rollout.MinorBackRunning, rollout.MinorBackFailed} {
		r.MinorBack.Phase = phase
		require.NoError(t, st.Save(r))
		renewed, err := m.Renew(context.Background())
		require.NoError(t, err)
		sort.Strings(renewed)
		assert.Equal(t, []string{"s1", "s2", "w1"}, renewed, "a %s cluster rollback keeps every node in upgrade mode", phase)
	}

	// done or cancelled: the engine lets the nodes go (RollbackActive cleared), and nothing is renewed any more
	for _, phase := range []string{rollout.MinorBackDone, rollout.MinorBackCancelled} {
		r.MinorBack.Phase = phase
		for i := range r.Nodes {
			r.Nodes[i].RollbackActive = false
		}
		require.NoError(t, st.Save(r))
		renewed, err := m.Renew(context.Background())
		require.NoError(t, err)
		assert.Empty(t, renewed, "a %s cluster rollback needs nothing", phase)
	}
}
