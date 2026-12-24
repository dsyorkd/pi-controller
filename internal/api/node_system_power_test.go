package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

func fastPower(t *testing.T) {
	t.Helper()
	// The watcher polls quickly in tests.
	t.Cleanup(services.SetPowerPollForTest(5 * time.Millisecond))
}

func TestARebootIsPlannedAcknowledgedAuditedAndFollowedUntilTheNodeIsBack(t *testing.T) {
	fastPower(t)
	agent := &fakeSystemAgent{power: &fakePower{boot: "boot-1", warnings: []string{"A K3s agent runs here"}}}
	srv, db := systemServer(t, agent)
	addNode(t, db)

	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/power/plan", "", `{"action":"reboot"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "A K3s agent runs here")

	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"reboot"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, "the warnings have to be acknowledged: "+rec.Body.String())
	assert.Nil(t, agent.power.applied)

	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"reboot","acknowledge":true}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.NotNil(t, agent.power.applied)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "power", act.Area)
	assert.Equal(t, "reboot", act.Action)

	// The node restarts: its boot id changes and it answers again.
	agent.power.mu.Lock()
	agent.power.boot = "boot-2"
	agent.power.mu.Unlock()
	require.Eventually(t, func() bool {
		r := rawCall(srv, "GET", "/api/v1/nodes/1/system/power", "", "")
		return strings.Contains(r.Body.String(), `"state":"back"`)
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, db.DB().First(&act).Error)
	assert.Contains(t, act.Detail, "restarted and answered again")
}

func TestAShutdownNeedsTheNodesNameAndIsFollowedUntilItStopsAnswering(t *testing.T) {
	fastPower(t)
	agent := &fakeSystemAgent{power: &fakePower{boot: "boot-1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"shutdown","confirm_hostname":"pi-05"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"shutdown"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Nil(t, agent.power.applied, "nothing reaches the node without the name")
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"shutdown","confirm_hostname":"pi-04"}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	agent.power.mu.Lock()
	agent.power.down = true
	agent.power.mu.Unlock()
	require.Eventually(t, func() bool {
		return strings.Contains(rawCall(srv, "GET", "/api/v1/nodes/1/system/power", "", "").Body.String(), `"state":"off"`)
	}, 3*time.Second, 10*time.Millisecond)
}

func TestThePlanSaysWhatTakingAClusterServerDownMeans(t *testing.T) {
	agent := &fakeSystemAgent{power: &fakePower{boot: "boot-1"}}
	srv, db := systemServer(t, agent)
	cl := models.Cluster{Name: "lab"}
	require.NoError(t, db.DB().Create(&cl).Error)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleMaster, Status: models.NodeStatusReady, ClusterID: &cl.ID}).Error)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/power/plan", "", `{"action":"reboot"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `only server of the cluster \"lab\"`)
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power", "", `{"action":"reboot"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, "a cluster's only server needs the warning acknowledged even when the node has none")

	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-05", IPAddress: "10.0.0.5", MACAddress: "02:00:00:00:00:05", Role: models.NodeRoleMaster, Status: models.NodeStatusReady, ClusterID: &cl.ID}).Error)
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/power/plan", "", `{"action":"reboot"}`)
	assert.Contains(t, rec.Body.String(), "not a majority")
}

func TestABadActionNeverReachesTheNode(t *testing.T) {
	agent := &fakeSystemAgent{power: &fakePower{boot: "boot-1"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	for _, path := range []string{"/api/v1/nodes/1/system/power/plan", "/api/v1/nodes/1/system/power"} {
		rec := rawCall(srv, "POST", path, "", `{"action":"hibernate"}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code, path+rec.Body.String())
	}
	assert.Empty(t, agent.calls)
}
