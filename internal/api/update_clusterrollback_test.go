package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
)

const crPath = "/api/v1/updates/rollouts/ro-minor/cluster-rollback"

// minorUpdateDone saves a finished minor K3s update of the server s1 that still holds its restore point.
func minorUpdateDone(t *testing.T) func(db *storage.Database) {
	return func(db *storage.Database) {
		st := services.NewRolloutStore(db)
		r, err := rollout.New("ro-minor", "home", updateplan.Plan{Batches: []updateplan.Batch{{Cluster: "home", Steps: []updateplan.Step{{Node: "s1", K3s: true}}}}})
		require.NoError(t, err)
		require.NoError(t, st.Create(r))
		r.Status = rollout.StatusDone
		r.Nodes[0].Changed, r.Nodes[0].Phase = true, rollout.PhaseUncordoned
		r.Nodes[0].Restore = &rollout.RestorePoint{K3sRef: "ro-minor", K3sVersion: "v1.34.12+k3s1", K3sBinary: true}
		require.NoError(t, st.Save(r))
	}
}

func TestClusterRollbackRoutesAskForTheConfirmationAndAuditTheStart(t *testing.T) {
	srv, db, agent := rolloutServer(t, minorUpdateDone(t))
	agent.dsSnap = time.Now().Add(-3 * time.Hour).Unix()

	// the plan says what is lost and what must be confirmed, and changes nothing
	rec := agentCall(srv, "GET", crPath, "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var plan services.ClusterRollbackPlan
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
	assert.Equal(t, "home", plan.TypeToConfirm)
	assert.Equal(t, agent.dsSnap, plan.SnapshotUnix)
	assert.Equal(t, time.Unix(agent.dsSnap, 0).UTC().Format(time.RFC3339), plan.SnapshotTime)
	assert.InDelta(t, 3*3600, plan.AgeSeconds, 5)
	assert.Equal(t, "s1", plan.Restore)
	all := strings.Join(plan.Warnings, "\n")
	for _, want := range []string{plan.SnapshotTime, "is lost", "API is down", "Nothing is deleted", "never carries on by itself"} {
		assert.Contains(t, all, want)
	}
	assert.Equal(t, []string{"check s1"}, agent.dsLog(), "the plan only checks")

	// without the confirmation nothing is stopped
	for name, body := range map[string]map[string]any{
		"no body":              {},
		"the wrong cluster":    {"cluster": "other", "snapshot_unix": agent.dsSnap},
		"the wrong snapshot":   {"cluster": "home", "snapshot_unix": agent.dsSnap + 60},
		"the name in capitals": {"cluster": "HOME", "snapshot_unix": agent.dsSnap},
	} {
		rec = agentCall(srv, "POST", crPath, "", "", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name+": "+rec.Body.String())
	}
	assert.NotContains(t, strings.Join(agent.dsLog(), ","), "stop", "nothing stopped without the confirmation")

	// confirmed: it runs, in the background, and is audited with the person who asked
	rec = agentCall(srv, "POST", crPath, "", "", map[string]any{"cluster": "home", "snapshot_unix": agent.dsSnap})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		r, err := services.NewRolloutStore(db).Load("ro-minor")
		return err == nil && r.MinorBack != nil && r.MinorBack.Phase == rollout.MinorBackDone
	}, 30*time.Second, 50*time.Millisecond)
	assert.Contains(t, strings.Join(agent.dsLog(), ","), "restore s1")
	var audited int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Where("area = ? AND action = ? AND target = ? AND result = ?", "update", "cluster_rollback", "ro-minor", models.NodeActionOK).Count(&audited).Error)
	assert.EqualValues(t, 1, audited)

	// it is over: asking again, or cancelling, is refused
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", crPath, "", "", map[string]any{"cluster": "home", "snapshot_unix": agent.dsSnap}).Code)
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", crPath+"/cancel", "", "", nil).Code)
}

func TestClusterRollbackOnlyOneRunsAtATimeAndAUpdateCannotTouchItsNodes(t *testing.T) {
	srv, db, agent := rolloutServer(t, minorUpdateDone(t))
	agent.dsSnap = time.Now().Add(-time.Hour).Unix()
	agent.dsHold, agent.dsRelease = "stop", make(chan struct{})
	body := map[string]any{"cluster": "home", "snapshot_unix": agent.dsSnap}

	require.Equal(t, http.StatusAccepted, agentCall(srv, "POST", crPath, "", "", body).Code)
	require.Eventually(t, func() bool { return strings.Contains(strings.Join(agent.dsLog(), ","), "stop s1") }, 20*time.Second, 20*time.Millisecond)

	// one engine per process: a second start, and a cancel, are refused while it runs
	rec := agentCall(srv, "POST", crPath, "", "", body)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "already in progress")
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", crPath+"/cancel", "", "", nil).Code)

	// the node belongs to the rollback: no other update may start on it, and it cannot be rolled back one node at a time
	rec = agentCall(srv, "POST", "/api/v1/updates/rollouts/ro-minor/rollback", "", "", map[string]any{"node": "s1"})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// and a new update that would include it is refused, with the same answer a node in another update gets
	rec = agentCall(srv, "POST", "/api/v1/updates/rollouts", "", "", map[string]any{"cluster": "home", "scope": "all", "allow_low_quorum": true, "confirmed_api_host": true})
	assert.Equal(t, http.StatusConflict, rec.Code, "starting an update while a cluster rollback holds the nodes: "+rec.Body.String())
	assert.Contains(t, rec.Body.String(), "s1")

	close(agent.dsRelease)
	require.Eventually(t, func() bool {
		r, err := services.NewRolloutStore(db).Load("ro-minor")
		return err == nil && r.MinorBack.Phase == rollout.MinorBackDone
	}, 30*time.Second, 50*time.Millisecond)
}

// Several requests at the same moment: exactly one is accepted, and every other one is told 409 at once. It must not be
// accepted with a 202 and then fail in the background.
func TestClusterRollbackOfSeveralRequestsAtOnceAcceptsOnlyOne(t *testing.T) {
	srv, _, agent := rolloutServer(t, minorUpdateDone(t))
	agent.dsSnap = time.Now().Add(-time.Hour).Unix()
	agent.dsHold, agent.dsRelease = "stop", make(chan struct{})
	body := map[string]any{"cluster": "home", "snapshot_unix": agent.dsSnap}

	const n = 8
	codes := make(chan int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func() {
			<-start
			codes <- agentCall(srv, "POST", crPath, "", "", body).Code
		}()
	}
	close(start)
	got := map[int]int{}
	for i := 0; i < n; i++ {
		got[<-codes]++
	}
	assert.Equal(t, 1, got[http.StatusAccepted], "answers: %v", got)
	assert.Equal(t, n-1, got[http.StatusConflict], "answers: %v", got)

	// a cancel while it runs is refused the same way, and once it has ended the next request is accepted again
	assert.Equal(t, http.StatusConflict, agentCall(srv, "POST", crPath+"/cancel", "", "", nil).Code)
	close(agent.dsRelease)
	require.Eventually(t, func() bool {
		rec := agentCall(srv, "POST", crPath+"/cancel", "", "", nil) // ended: the answer is "already ended", no longer "in progress"
		return rec.Code == http.StatusConflict && !strings.Contains(rec.Body.String(), "in progress")
	}, 30*time.Second, 100*time.Millisecond)
}
