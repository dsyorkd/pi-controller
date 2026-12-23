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
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

type noRepl struct{}

func (noRepl) Replicate(replicated.Command) error { return nil }

type fakeVoters struct{ removed []string }

func (*fakeVoters) AddVoter(string, string) error    { return nil }
func (*fakeVoters) AddNonvoter(string, string) error { return nil }
func (f *fakeVoters) RemoveServer(id string) error   { f.removed = append(f.removed, id); return nil }

func enrolServer(t *testing.T) (*Server, *middleware.AuthManager, *fakeVoters) {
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
	enrol, err := services.NewFleetEnrolService(db, caSvc)
	require.NoError(t, err)
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	voters := &fakeVoters{}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db,
		WithAuthManager(am), WithCA(caSvc), WithFleetEnrol(enrol), WithReplication(noRepl{}, voters))
	return srv, am, voters
}

func post(srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestEnrolmentTokensAreForAdminsAndCheckTheirInput(t *testing.T) {
	srv, am, _ := enrolServer(t)
	admin, err := am.GenerateToken("1", "admin", "access")
	require.NoError(t, err)
	viewer, err := am.GenerateToken("2", "viewer", "access")
	require.NoError(t, err)
	good := `{"id":"pi-04","address":"10.0.0.4"}`
	const path = "/api/v1/fleet/enrol-tokens"

	assert.Equal(t, http.StatusUnauthorized, post(srv, "POST", path, "", good).Code)
	assert.Equal(t, http.StatusForbidden, post(srv, "POST", path, viewer, good).Code)
	assert.Equal(t, http.StatusBadRequest, post(srv, "POST", path, admin, `{"id":"pi-04"}`).Code)
	assert.Equal(t, http.StatusBadRequest, post(srv, "POST", path, admin, `not json`).Code)
	for _, bad := range []string{
		`{"id":"pi/04","address":"10.0.0.4"}`,
		`{"id":"pi 04","address":"10.0.0.4"}`,
		`{"id":"pi-04","address":"not a host"}`,
		`{"id":"pi-04","address":"10.0.0.4:99999"}`,
		`{"id":"pi-04","address":"10.0.0.4","minutes":100000}`,
	} {
		assert.Equal(t, http.StatusBadRequest, post(srv, "POST", path, admin, bad).Code, bad)
	}

	rec := post(srv, "POST", path, admin, good)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var out map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.NotEmpty(t, out["token"])
	assert.NotContains(t, rec.Body.String(), "PRIVATE KEY", "the controller never holds a node's key")
}

func TestAnEnrolmentNeedsTheTokenAndCannotBeReplayed(t *testing.T) {
	srv, am, _ := enrolServer(t)
	admin, err := am.GenerateToken("1", "admin", "access")
	require.NoError(t, err)
	rec := post(srv, "POST", "/api/v1/fleet/enrol-tokens", admin, `{"id":"pi-04","address":"10.0.0.4"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var tok map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tok))

	key, err := ca.NewKey()
	require.NoError(t, err)
	csr, err := ca.NewCSR(key, "pi-04")
	require.NoError(t, err)
	tokenID, mac, err := ca.TokenMAC(tok["token"], csr)
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]string{"token_id": tokenID, "csr": string(csr), "mac": mac})

	// No login is needed, but a wrong proof is refused.
	wrong, _ := json.Marshal(map[string]string{"token_id": tokenID, "csr": string(csr), "mac": "00"})
	assert.Equal(t, http.StatusUnauthorized, post(srv, "POST", "/api/v1/fleet/enrol", "", string(wrong)).Code)
	assert.Equal(t, http.StatusBadRequest, post(srv, "POST", "/api/v1/fleet/enrol", "", `{}`).Code)

	ok := post(srv, "POST", "/api/v1/fleet/enrol", "", string(body))
	require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
	assert.Contains(t, ok.Body.String(), "CERTIFICATE")
	assert.NotContains(t, ok.Body.String(), "PRIVATE KEY")
	assert.Equal(t, http.StatusUnauthorized, post(srv, "POST", "/api/v1/fleet/enrol", "", string(body)).Code, "a token works once")
}

func TestRemovingAFleetNodeIsForAdmins(t *testing.T) {
	srv, am, voters := enrolServer(t)
	admin, _ := am.GenerateToken("1", "admin", "access")
	viewer, _ := am.GenerateToken("2", "viewer", "access")
	assert.Equal(t, http.StatusForbidden, post(srv, "DELETE", "/api/v1/fleet/voters/pi-04", viewer, "").Code)
	assert.Equal(t, http.StatusOK, post(srv, "DELETE", "/api/v1/fleet/voters/pi-04", admin, "").Code)
	assert.Equal(t, []string{"pi-04"}, voters.removed)
}
