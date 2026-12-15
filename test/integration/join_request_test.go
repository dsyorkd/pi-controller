package integration

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func requestBody(name, mac string) map[string]interface{} {
	return map[string]interface{}{"name": name, "ip_address": "10.0.0.8", "mac_address": mac, "architecture": "arm64", "cpu_cores": 4}
}

type polled struct {
	Status     string      `json:"status"`
	Collected  bool        `json:"collected"`
	Node       models.Node `json:"node"`
	AgentToken string      `json:"agent_token"`
}

func poll(t *testing.T, srvPoll func() (int, []byte)) polled {
	t.Helper()
	code, body := srvPoll()
	require.Equal(t, http.StatusOK, code, string(body))
	var p polled
	require.NoError(t, json.Unmarshal(body, &p))
	return p
}

// A node asks to join with no token, an admin approves it, and only the node gets its agent token.
func TestApproveInUIFlow(t *testing.T) {
	srv := newAuthServer(t)
	admin := login(t, srv)

	w := postJSON(t, srv, "/api/v1/join-requests", requestBody("pi-ask", "02:00:00:00:cc:01"), "")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct {
		ID        uint   `json:"id"`
		PollToken string `json:"poll_token"`
		Code      string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	assert.Regexp(t, `^\d{3} \d{3}$`, created.Code)
	pollNow := func() (int, []byte) {
		r := postJSON(t, srv, "/api/v1/join-requests/poll", map[string]string{"poll_token": created.PollToken}, "")
		return r.Code, r.Body.Bytes()
	}

	assert.Equal(t, "pending", poll(t, pollNow).Status)

	// Only a signed-in admin can see or decide requests, and the list never carries the poll token.
	assert.Equal(t, http.StatusUnauthorized, getWithToken(srv, "/api/v1/join-requests", "").Code)
	list := getWithToken(srv, "/api/v1/join-requests", admin.AccessToken)
	require.Equal(t, http.StatusOK, list.Code, list.Body.String())
	assert.Contains(t, list.Body.String(), "pi-ask")
	assert.Contains(t, list.Body.String(), created.Code)
	assert.NotContains(t, list.Body.String(), created.PollToken)
	id := "/api/v1/join-requests/" + strconv.Itoa(int(created.ID))
	assert.Equal(t, http.StatusUnauthorized, postJSON(t, srv, id+"/approve", map[string]string{}, "").Code)

	w = postJSON(t, srv, id+"/approve", map[string]string{}, admin.AccessToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "agent_token", "the admin never receives the node's token")

	got := poll(t, pollNow)
	assert.Equal(t, "approved", got.Status)
	assert.Equal(t, "pi-ask", got.Node.Name)
	assert.NotEmpty(t, got.AgentToken)

	// The token is handed over once.
	again := poll(t, pollNow)
	assert.Equal(t, "approved", again.Status)
	assert.True(t, again.Collected)
	assert.Empty(t, again.AgentToken)

	// A request cannot be decided twice, and it is no longer listed.
	assert.Equal(t, http.StatusConflict, postJSON(t, srv, id+"/approve", map[string]string{}, admin.AccessToken).Code)
	assert.NotContains(t, getWithToken(srv, "/api/v1/join-requests", admin.AccessToken).Body.String(), "pi-ask")
}

func TestJoinRequestDenied(t *testing.T) {
	srv := newAuthServer(t)
	admin := login(t, srv)
	w := postJSON(t, srv, "/api/v1/join-requests", requestBody("pi-nope", "02:00:00:00:cc:02"), "")
	require.Equal(t, http.StatusCreated, w.Code)
	var created struct {
		ID        uint   `json:"id"`
		PollToken string `json:"poll_token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))

	d := postJSON(t, srv, "/api/v1/join-requests/"+strconv.Itoa(int(created.ID))+"/deny", map[string]string{}, admin.AccessToken)
	require.Equal(t, http.StatusNoContent, d.Code, d.Body.String())

	r := postJSON(t, srv, "/api/v1/join-requests/poll", map[string]string{"poll_token": created.PollToken}, "")
	require.Equal(t, http.StatusOK, r.Code)
	assert.Contains(t, r.Body.String(), `"denied"`)
	assert.NotContains(t, getWithToken(srv, "/api/v1/nodes", admin.AccessToken).Body.String(), "pi-nope")
}

func TestJoinRequestValidationAndPollAuth(t *testing.T) {
	srv := newAuthServer(t)
	assert.Equal(t, http.StatusBadRequest, postJSON(t, srv, "/api/v1/join-requests", requestBody("bad name!", "02:00:00:00:cc:03"), "").Code)
	assert.Equal(t, http.StatusBadRequest, postJSON(t, srv, "/api/v1/join-requests", map[string]interface{}{"name": "x"}, "").Code)
	assert.Equal(t, http.StatusUnauthorized, postJSON(t, srv, "/api/v1/join-requests/poll", map[string]string{"poll_token": "pirp_nope"}, "").Code)
}
