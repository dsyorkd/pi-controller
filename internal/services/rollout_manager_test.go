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

func newManager(t *testing.T, build func(id, cluster string) (*rollout.Engine, error)) (*RolloutManager, *RolloutStore) {
	t.Helper()
	st := NewRolloutStore(newK3sFixture(t).db)
	if build == nil {
		build = func(string, string) (*rollout.Engine, error) { return &rollout.Engine{Store: st}, nil }
	}
	return NewRolloutManager(st, build), st
}

func TestManagerGivesEveryRolloutItsOwnIDAndRefusesABusyNode(t *testing.T) {
	m, _ := newManager(t, nil)
	a, err := m.Create("home", planOf("n1", "n2"))
	require.NoError(t, err)
	b, err := m.Create("home", planOf("n3"))
	require.NoError(t, err)
	assert.NotEqual(t, a.ID, b.ID)

	_, err = m.Create("home", planOf("n2", "n4"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConflict))
	_, err = m.Create("home", planOf("n4"))
	require.NoError(t, err, "n4 was not claimed by the refused one")
}

func TestManagerRefusesAnIncompleteEngineBeforeSavingAnything(t *testing.T) {
	m, st := newManager(t, func(string, string) (*rollout.Engine, error) {
		return nil, errors.New("no way to read a node's K3s version")
	})
	_, err := m.Create("home", planOf("n1"))
	require.Error(t, err)
	rs, lerr := st.List(false)
	require.NoError(t, lerr)
	assert.Empty(t, rs)
}

func TestManagerRefusesAPlanWithOpenQuestions(t *testing.T) {
	m, _ := newManager(t, nil)
	p := planOf("n1")
	p.Batches[0].Steps[0].NeedsAsk = []string{"confirm the minor upgrade"}
	_, err := m.Create("home", p)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidInput))
}

func TestManagerKeepsOneEnginePerRolloutAndBuildsOneAfterARestart(t *testing.T) {
	built := 0
	m, st := newManager(t, nil)
	m.build = func(string, string) (*rollout.Engine, error) {
		built++
		return &rollout.Engine{Store: st}, nil
	}
	r, err := m.Create("home", planOf("n1"))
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
	r, err := m.Create("home", planOf("n1"))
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
	_, err = m.Create("home", planOf("n1"))
	require.NoError(t, err, "n1 is free again")
}
