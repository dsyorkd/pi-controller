package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
)

type quietRotator struct{ exportedBy string }

func (*quietRotator) Start(rotation.StartOptions) error { return nil }
func (*quietRotator) Status() (rotation.Status, error)  { return rotation.Status{}, nil }
func (*quietRotator) Abort() error                      { return nil }
func (*quietRotator) Without(...string) error           { return nil }
func (q *quietRotator) Export(who string) (string, int, error) {
	q.exportedBy = who
	return "a-secret-for-the-route-test", 1, nil
}

// Changing the fleet secret and reading it out are for admins only, and the export is asked for by name.
func TestTheFleetSecretRoutesAreForAdminsOnly(t *testing.T) {
	rot := &quietRotator{}
	srv, am, _ := enrolServer(t, WithSecretRotation(rot))
	admin, err := am.GenerateSessionToken("1", "admin", "admin", "access", 0)
	require.NoError(t, err)
	operator, err := am.GenerateSessionToken("3", "operator", "operator", "access", 0)
	require.NoError(t, err)
	viewer, err := am.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
	require.NoError(t, err)

	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/v1/fleet/secret/rotation"},
		{"POST", "/api/v1/fleet/secret/rotation"},
		{"DELETE", "/api/v1/fleet/secret/rotation"},
		{"POST", "/api/v1/fleet/secret/rotation/without"},
		{"POST", "/api/v1/fleet/secret/export"},
	} {
		assert.Equal(t, http.StatusUnauthorized, post(srv, rt.method, rt.path, "", `{}`).Code, "no sign-in: "+rt.method+" "+rt.path)
		assert.Equal(t, http.StatusForbidden, post(srv, rt.method, rt.path, viewer, `{}`).Code, "viewer: "+rt.method+" "+rt.path)
		assert.Equal(t, http.StatusForbidden, post(srv, rt.method, rt.path, operator, `{}`).Code, "operator: "+rt.method+" "+rt.path)
	}
	assert.Empty(t, rot.exportedBy, "nobody but an admin got to the export")

	rec := post(srv, "POST", "/api/v1/fleet/secret/export", admin, `{}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "admin", rot.exportedBy)
	assert.Equal(t, http.StatusOK, post(srv, "GET", "/api/v1/fleet/secret/rotation", admin, "").Code)
}
