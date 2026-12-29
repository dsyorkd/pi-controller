package services

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

func newRollout(t *testing.T, id string, nodes ...string) *rollout.Rollout {
	t.Helper()
	r := &rollout.Rollout{ID: id, Cluster: "home", Status: rollout.StatusReady}
	for _, n := range nodes {
		r.Nodes = append(r.Nodes, rollout.NodeState{Step: updateplan.Step{Node: n}})
	}
	return r
}

func TestRolloutStoreRoundTripAndNotFound(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	_, err := st.Load("nope")
	assert.True(t, errors.Is(err, rollout.ErrNotFound))
	assert.True(t, errors.Is(st.Save(newRollout(t, "ghost", "a")), rollout.ErrNotFound), "saving an unknown rollout does not invent it")

	r := newRollout(t, "ro-1", "a", "b")
	require.NoError(t, st.Create(r))
	r.Cursor, r.Status = 1, rollout.StatusRunning
	r.Nodes[0].Changed = true
	require.NoError(t, st.Save(r))
	got, err := st.Load("ro-1")
	require.NoError(t, err)
	assert.Equal(t, 1, got.Cursor)
	assert.Equal(t, rollout.StatusRunning, got.Status)
	assert.True(t, got.Nodes[0].Changed)
}

func TestRolloutIDsAreUniqueAndSafeForTheNode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id, err := NewRolloutID()
		require.NoError(t, err)
		assert.Regexp(t, `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`, id)
		assert.False(t, seen[id])
		seen[id] = true
	}
	st := NewRolloutStore(newK3sFixture(t).db)
	require.NoError(t, st.Create(newRollout(t, "ro-same", "a")))
	assert.Error(t, st.Create(newRollout(t, "ro-same", "b")), "an id is never reused")
	_, err := st.Load("ro-same")
	require.NoError(t, err)
}

func TestOneActiveRolloutPerNode(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	require.NoError(t, st.Create(newRollout(t, "ro-1", "a", "b")))

	err := st.Create(newRollout(t, "ro-2", "b", "c"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNodeInRollout))
	assert.Contains(t, err.Error(), "b")
	_, lerr := st.Load("ro-2")
	assert.True(t, errors.Is(lerr, rollout.ErrNotFound), "a refused rollout leaves nothing behind, c is not claimed")
	require.NoError(t, st.Create(newRollout(t, "ro-3", "c")))

	// paused still holds its nodes; done or aborted lets them go
	r, err := st.Load("ro-1")
	require.NoError(t, err)
	r.Status = rollout.StatusPaused
	require.NoError(t, st.Save(r))
	assert.Error(t, st.Create(newRollout(t, "ro-4", "a")))
	r.Status = rollout.StatusAborted
	require.NoError(t, st.Save(r))
	require.NoError(t, st.Create(newRollout(t, "ro-4", "a")))
}

func TestTwoRequestsAtOnceCannotBothClaimANode(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, _ := NewRolloutID()
			results[i] = st.Create(newRollout(t, id, "shared"))
		}(i)
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		if err == nil {
			won++
		}
	}
	assert.Equal(t, 1, won)
}

func TestRecoverPausesARunningRolloutAndNeverContinuesIt(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	r := newRollout(t, "ro-1", "a", "b")
	require.NoError(t, st.Create(r))
	r.Status = rollout.StatusRunning
	r.Nodes[0].InFlight = "packages"
	r.Nodes[0].Changed = true
	r.Nodes[0].Restore = &rollout.RestorePoint{Ref: "rp-1", K3sRef: "ro-1"}
	require.NoError(t, st.Save(r))
	done := newRollout(t, "ro-2", "c")
	require.NoError(t, st.Create(done))
	done.Status = rollout.StatusDone
	require.NoError(t, st.Save(done))

	ids, err := st.Recover(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"ro-1"}, ids)

	got, err := st.Load("ro-1")
	require.NoError(t, err)
	assert.Equal(t, rollout.StatusPaused, got.Status)
	assert.Contains(t, got.Message, "packages")
	assert.True(t, got.Nodes[0].Changed, "what was changed stays recorded")
	require.NotNil(t, got.Nodes[0].Restore, "the restore point stays")
	assert.Equal(t, "ro-1", got.Nodes[0].Restore.K3sRef)
	assert.Error(t, st.Create(newRollout(t, "ro-9", "a")), "its nodes stay claimed")

	again, err := st.Recover(context.Background())
	require.NoError(t, err)
	assert.Empty(t, again, "a second start has nothing more to pause")
	d, err := st.Load("ro-2")
	require.NoError(t, err)
	assert.Equal(t, rollout.StatusDone, d.Status)
}

func TestAClusterRollbackHoldsItsNodesUntilItEnds(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	r := newRollout(t, "ro-up", "a", "b")
	require.NoError(t, st.Create(r))
	r.Status = rollout.StatusDone
	require.NoError(t, st.Save(r))

	// started: another update cannot take the nodes, also once the rollback has failed
	r.MinorBack = &rollout.MinorBack{Phase: rollout.MinorBackRunning, Servers: []string{"a", "b"}}
	require.NoError(t, st.Save(r))
	err := st.Create(newRollout(t, "ro-other", "b", "c"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNodeInRollout))
	r.MinorBack.Phase = rollout.MinorBackFailed
	require.NoError(t, st.Save(r))
	assert.True(t, errors.Is(st.Create(newRollout(t, "ro-other2", "a")), ErrNodeInRollout), "a failed rollback still holds")

	// finished: the nodes are free again
	r.MinorBack.Phase = rollout.MinorBackDone
	require.NoError(t, st.Save(r))
	require.NoError(t, st.Create(newRollout(t, "ro-after", "a", "b")))
}

func TestAClusterRollbackCannotStartOnNodesAnUpdateHolds(t *testing.T) {
	st := NewRolloutStore(newK3sFixture(t).db)
	done := newRollout(t, "ro-up", "a", "b")
	require.NoError(t, st.Create(done))
	done.Status = rollout.StatusDone
	require.NoError(t, st.Save(done))
	require.NoError(t, st.Create(newRollout(t, "ro-running", "b")))

	done.MinorBack = &rollout.MinorBack{Phase: rollout.MinorBackRunning, Servers: []string{"a", "b"}}
	err := st.Save(done)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNodeInRollout))
	assert.Contains(t, err.Error(), "b")
}
