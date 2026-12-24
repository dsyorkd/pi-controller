package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

func TestOperatorsCannotRepointOrReassignANode(t *testing.T) {
	srv, _ := plainAuthServer(t)
	am := srv.authManager
	for i, role := range []string{"admin", "viewer", "operator"} {
		require.NoError(t, srv.database.DB().Create(&models.User{ID: uint(i + 1), Username: role, PasswordHash: "x", Role: role}).Error)
	}
	admin, err := am.GenerateSessionToken("1", "admin", "admin", "access", 0)
	require.NoError(t, err)
	operator, err := am.GenerateSessionToken("3", "operator", "operator", "access", 0)
	require.NoError(t, err)

	rec := post(srv, "POST", "/api/v1/nodes", admin, `{"name":"pi-1","ip_address":"192.0.2.10","mac_address":"aa:bb:cc:00:00:01","role":"worker"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	path := "/api/v1/nodes/1"

	// Where a node is, and what role or cluster it has, decide where its credentials go.
	for _, body := range []string{`{"ip_address":"198.51.100.9"}`, `{"mac_address":"aa:bb:cc:00:00:09"}`,
		`{"status":"ready"}`, `{"role":"master"}`, `{"cluster_id":1}`} {
		assert.Equal(t, http.StatusForbidden, post(srv, "PUT", path, operator, body).Code, body)
	}
	// Sending the whole record back unchanged, with a new name, is not a change.
	rec = post(srv, "GET", path, operator, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, http.StatusOK, post(srv, "PUT", path, operator,
		`{"name":"pi-whole","ip_address":"192.0.2.10","mac_address":"AA:BB:CC:00:00:01","status":"discovered","role":"worker"}`).Code)
	// Ordinary edits stay with operators.
	assert.Equal(t, http.StatusOK, post(srv, "PUT", path, operator, `{"name":"pi-renamed"}`).Code)
	assert.Equal(t, http.StatusForbidden, post(srv, "PUT", path, operator, `{"node_name":"other-k8s-node"}`).Code)
	// Admins can do both.
	assert.Equal(t, http.StatusOK, post(srv, "PUT", path, admin, `{"ip_address":"192.0.2.11"}`).Code)

	// Registering a machine by hand names an address that will receive credentials.
	assert.Equal(t, http.StatusForbidden, post(srv, "POST", "/api/v1/nodes", operator,
		`{"name":"pi-2","ip_address":"192.0.2.12","mac_address":"aa:bb:cc:00:00:02"}`).Code)
}
