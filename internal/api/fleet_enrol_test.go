package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

type noRepl struct{}

func (noRepl) Replicate(replicated.Command) error { return nil }

type fakeVoters struct{ removed []string }

func (*fakeVoters) AddVoter(string, string) error    { return nil }
func (*fakeVoters) AddNonvoter(string, string) error { return nil }
func (f *fakeVoters) RemoveServer(id string) error   { f.removed = append(f.removed, id); return nil }

func enrolServer(t *testing.T, extra ...Option) (*Server, *middleware.AuthManager, *fakeVoters) {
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
	// Tokens only count while the account behind them exists: 1 is an admin, 2 a viewer.
	require.NoError(t, db.DB().Create(&models.User{ID: 1, Username: "admin", PasswordHash: "x", Role: "admin"}).Error)
	require.NoError(t, db.DB().Create(&models.User{ID: 2, Username: "viewer", PasswordHash: "x", Role: "viewer"}).Error)
	require.NoError(t, db.DB().Create(&models.User{ID: 3, Username: "operator", PasswordHash: "x", Role: "operator"}).Error)
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db,
		append([]Option{WithAuthManager(am), WithCA(caSvc), WithFleetEnrol(enrol), WithReplication(noRepl{}, voters)}, extra...)...)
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
	admin, err := am.GenerateSessionToken("1", "admin", "admin", "access", 0)
	require.NoError(t, err)
	viewer, err := am.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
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
	admin, err := am.GenerateSessionToken("1", "admin", "admin", "access", 0)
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
	admin, _ := am.GenerateSessionToken("1", "admin", "admin", "access", 0)
	viewer, _ := am.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
	assert.Equal(t, http.StatusForbidden, post(srv, "DELETE", "/api/v1/fleet/voters/pi-04", viewer, "").Code)
	assert.Equal(t, http.StatusOK, post(srv, "DELETE", "/api/v1/fleet/voters/pi-04", admin, "").Code)
	assert.Equal(t, []string{"pi-04"}, voters.removed)
}

func TestThePublicEnrolRouteIsRateLimited(t *testing.T) {
	srv, _, _ := enrolServer(t)
	limited := false
	for i := 0; i < 200 && !limited; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/enrol", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.9:40000" // not on the loopback exemption
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		limited = rec.Code == http.StatusTooManyRequests
	}
	assert.True(t, limited, "guessing at the public enrol route is slowed down like any other public route")
}

func TestTheFleetIdentityRouteShowsWhenTheCertificateRunsOut(t *testing.T) {
	status := &services.CertStatus{}
	status.Record(time.Now().Add(40*24*time.Hour), errors.New("no leader yet"))
	srv2, am2, _ := enrolServer(t, WithFleetIdentity(status))
	viewer, err := am2.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, post(srv2, "GET", "/api/v1/fleet/identity", "", "").Code)
	rec := post(srv2, "GET", "/api/v1/fleet/identity", viewer, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out services.CertStatusView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.InDelta(t, 40, out.DaysLeft, 1)
	assert.Equal(t, "no leader yet", out.LastError)
}
