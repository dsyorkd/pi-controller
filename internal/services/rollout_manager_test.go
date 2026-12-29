package services

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

func planOf(nodes ...string) updateplan.Plan {
	b := updateplan.Batch{Cluster: "home"}
	for _, n := range nodes {
		b.Steps = append(b.Steps, updateplan.Step{Node: n, Packages: true})
	}
	return updateplan.Plan{Batches: []updateplan.Batch{b}}
}

func newManager(t *testing.T, build func(r *rollout.Rollout) (*rollout.Engine, error)) (*RolloutManager, *RolloutStore) {
	t.Helper()
	st := NewRolloutStore(newK3sFixture(t).db)
	if build == nil {
		build = func(*rollout.Rollout) (*rollout.Engine, error) { return &rollout.Engine{Store: st}, nil }
	}
	return NewRolloutManager(st, build), st
}

func TestManagerGivesEveryRolloutItsOwnIDAndRefusesABusyNode(t *testing.T) {
	m, _ := newManager(t, nil)
	a, err := m.Create("home", planOf("n1", "n2"), rollout.Settings{})
	require.NoError(t, err)
	b, err := m.Create("home", planOf("n3"), rollout.Settings{})
	require.NoError(t, err)
	assert.NotEqual(t, a.ID, b.ID)

	_, err = m.Create("home", planOf("n2", "n4"), rollout.Settings{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	_, err = m.Create("home", planOf("n4"), rollout.Settings{})
	require.NoError(t, err, "n4 was not claimed by the refused one")
}

func TestManagerRefusesAnIncompleteEngineBeforeSavingAnything(t *testing.T) {
	m, st := newManager(t, func(*rollout.Rollout) (*rollout.Engine, error) {
		return nil, errors.New("no way to read a node's K3s version")
	})
	_, err := m.Create("home", planOf("n1"), rollout.Settings{})
	require.Error(t, err)
	rs, lerr := st.List(false)
	require.NoError(t, lerr)
	assert.Empty(t, rs)
}

func TestManagerRefusesAPlanWithOpenQuestions(t *testing.T) {
	m, _ := newManager(t, nil)
	p := planOf("n1")
	p.Batches[0].Steps[0].NeedsAsk = []string{"confirm the minor upgrade"}
	_, err := m.Create("home", p, rollout.Settings{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidInput))
}

func TestManagerKeepsOneEnginePerRolloutAndBuildsOneAfterARestart(t *testing.T) {
	built := 0
	m, st := newManager(t, nil)
	m.build = func(*rollout.Rollout) (*rollout.Engine, error) {
		built++
		return &rollout.Engine{Store: st}, nil
	}
	r, err := m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
	e1, err := m.Engine(r.ID)
	require.NoError(t, err)
	e2, err := m.Engine(r.ID)
	require.NoError(t, err)
	assert.Same(t, e1, e2)
	assert.Equal(t, 1, built)

	// after a restart: a new manager over the same store
	r.Status = rollout.StatusRunning
	require.NoError(t, st.Save(r))
	_, err = st.Recover(context.Background())
	require.NoError(t, err)
	m2 := NewRolloutManager(st, m.build)
	_, err = m2.Engine(r.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, built)
	active, known := m2.RolloutActive(context.Background(), r.ID)
	assert.True(t, active && known, "paused after the restart still holds its restore points")
}

func TestManagerEndedRolloutHasNoEngineAndReleasesItsNodes(t *testing.T) {
	m, _ := newManager(t, nil)
	r, err := m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
	require.NoError(t, m.Abort(context.Background(), r.ID))

	_, err = m.Engine(r.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	_, err = m.Engine("unknown")
	assert.True(t, errors.Is(err, rollout.ErrNotFound))

	active, known := m.RolloutActive(context.Background(), r.ID)
	assert.False(t, active)
	assert.True(t, known)
	_, known = m.RolloutActive(context.Background(), "unknown")
	assert.False(t, known, "an unknown rollout keeps whatever the caller holds")
	_, err = m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err, "n1 is free again")
}

func TestAbortedRolloutKeepsAChangedNodeUntilItIsRolledBackOrReleased(t *testing.T) {
	ctx := context.Background()
	m, st := newManager(t, nil)
	r, err := m.Create("home", planOf("n1", "n2", "n3"), rollout.Settings{})
	require.NoError(t, err)
	// n1 was changed, n2 was changed and rolled back, n3 was never touched
	r.Status = rollout.StatusPaused
	r.Nodes[0].Changed = true
	r.Nodes[1].RolledBack = true
	require.NoError(t, st.Save(r))
	require.NoError(t, m.Abort(ctx, r.ID))

	// the rollback of n1 is still possible: the manager hands out an engine
	_, err = m.Engine(r.ID)
	require.NoError(t, err, "rollback must work on an aborted rollout")
	active, known := m.RolloutActive(ctx, r.ID)
	assert.True(t, active && known, "the node page must keep the pin")

	// n1 stays locked; n2 and n3 are free
	_, err = m.Create("home", planOf("n1"), rollout.Settings{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	_, err = m.Create("home", planOf("n2", "n3"), rollout.Settings{})
	require.NoError(t, err)

	// a person releases n1 without rolling back: the rollout no longer holds anything of it
	require.NoError(t, st.ReleaseNode(r.ID, "n1"))
	_, err = m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
	assert.Error(t, st.ReleaseNode("unknown", "n1"))

	// the record says it was released, so the rollout no longer looks active
	got, err := st.Load(r.ID)
	require.NoError(t, err)
	assert.True(t, got.Nodes[0].Released)
	active, _ = m.RolloutActive(ctx, r.ID)
	assert.False(t, active, "nothing is held any more")
	_, err = m.Engine(r.ID)
	assert.Error(t, err)
	// n3 never changed, n2 was rolled back: nothing to release
	assert.True(t, errors.Is(st.ReleaseNode(r.ID, "n3"), ErrConflict))
	assert.True(t, errors.Is(st.ReleaseNode(r.ID, "n9"), ErrNotFound))
	assert.True(t, errors.Is(st.ReleaseNode(r.ID, "n1"), ErrConflict), "a second release has nothing to release")
}

func TestRollingBackTheLastChangedNodeOfAnAbortedRolloutFreesIt(t *testing.T) {
	ctx := context.Background()
	m, st := newManager(t, nil)
	r, err := m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
	r.Status = rollout.StatusPaused
	r.Nodes[0].Changed = true
	require.NoError(t, st.Save(r))
	require.NoError(t, m.Abort(ctx, r.ID))
	_, err = m.Create("home", planOf("n1"), rollout.Settings{})
	require.Error(t, err)

	got, err := st.Load(r.ID)
	require.NoError(t, err)
	got.Nodes[0].RolledBack, got.Nodes[0].Changed = true, false // what a finished rollback records
	require.NoError(t, st.Save(got))

	active, _ := m.RolloutActive(ctx, r.ID)
	assert.False(t, active)
	_, err = m.Engine(r.ID)
	require.Error(t, err, "nothing left to roll back")
	_, err = m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
}

func TestReleaseNodeRefusesARolloutThatHasNotEnded(t *testing.T) {
	m, st := newManager(t, nil)
	r, err := m.Create("home", planOf("n1"), rollout.Settings{})
	require.NoError(t, err)
	err = st.ReleaseNode(r.ID, "n1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
}

func TestManagerSavesTheSettingsWithTheRolloutAndHandsThemToTheBuilder(t *testing.T) {
	var seen rollout.Settings
	m, st := newManager(t, nil)
	m.build = func(r *rollout.Rollout) (*rollout.Engine, error) {
		seen = r.Settings
		return &rollout.Engine{Store: st}, nil
	}
	want := rollout.Settings{TargetK3s: "v1.34.13+k3s1", AllowNetboot: []string{"n1"}, AutoRollbackFailing: true, SoakSeconds: 60}
	r, err := m.Create("home", planOf("n1"), want)
	require.NoError(t, err)
	assert.Equal(t, want, seen)
	got, err := st.Load(r.ID)
	require.NoError(t, err)
	assert.Equal(t, want, got.Settings)

	// a new manager after a restart builds from the saved settings
	seen = rollout.Settings{}
	_, err = NewRolloutManager(st, m.build).Engine(r.ID)
	require.NoError(t, err)
	assert.Equal(t, want, seen)
}
