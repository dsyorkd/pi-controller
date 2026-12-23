package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

type noRepl struct{}

func (noRepl) Replicate(replicated.Command) error { return nil }

type noVoters struct{}

func (noVoters) AddVoter(string, string) error    { return nil }
func (noVoters) AddNonvoter(string, string) error { return nil }

func inviteServer(t *testing.T) (*Server, *middleware.AuthManager) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	dir := t.TempDir()
	db, err := storage.New(&storage.Config{Path: filepath.Join(dir, "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	caSvc := services.NewCAService(db, dir)
	_, err = caSvc.Init("test fleet")
	require.NoError(t, err)
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db,
		WithAuthManager(am), WithCA(caSvc), WithReplication(noRepl{}, noVoters{}))
	return srv, am
}

func invite(srv *Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/invite", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestFleetInviteIsForAdminsAndChecksItsInput(t *testing.T) {
	srv, am := inviteServer(t)
	admin, err := am.GenerateToken("1", "admin", "access")
	require.NoError(t, err)
	viewer, err := am.GenerateToken("2", "viewer", "access")
	require.NoError(t, err)
	good := `{"id":"pi-04","address":"10.0.0.4"}`

	assert.Equal(t, http.StatusUnauthorized, invite(srv, "", good).Code, "a login is required")
	assert.Equal(t, http.StatusForbidden, invite(srv, viewer, good).Code, "a viewer cannot make node identities")

	assert.Equal(t, http.StatusBadRequest, invite(srv, admin, `{"id":"pi-04"}`).Code, "an address is required")
	assert.Equal(t, http.StatusBadRequest, invite(srv, admin, `not json`).Code)
	for _, bad := range []string{
		`{"id":"pi/04","address":"10.0.0.4"}`,
		`{"id":"pi 04","address":"10.0.0.4"}`,
		`{"id":"pi-04","address":"not a host"}`,
		`{"id":"pi-04","address":"10.0.0.4:99999"}`,
	} {
		assert.Equal(t, http.StatusBadRequest, invite(srv, admin, bad).Code, bad)
	}

	rec := invite(srv, admin, good)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "the response holds a private key")
	var out map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Contains(t, out["cert"], "CERTIFICATE")
	assert.Contains(t, out["key"], "PRIVATE KEY")
}
