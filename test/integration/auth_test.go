package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const testAdminPassword = `s3cret'pass;word"`

func newAuthServer(t *testing.T) *api.Server {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development") // allow plain HTTP in httptest

	log := logger.Default()
	db, err := storage.New(&storage.Config{
		Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error",
	}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)

	generated, err := services.NewAuthService(db, am, log).EnsureAdmin(testAdminPassword)
	require.NoError(t, err)
	assert.Empty(t, generated, "no password is generated when one is supplied")

	return api.New(&config.APIConfig{Host: "localhost", Port: 8080, AuthEnabled: true, ReadTimeout: "30s", WriteTimeout: "30s"},
		log, db, api.WithAuthManager(am))
}

func postJSON(t *testing.T, srv *api.Server, path string, body interface{}, token string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest("POST", path, bytes.NewBuffer(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func getWithToken(srv *api.Server, path, token string) *httptest.ResponseRecorder {
	req, _ := http.NewRequest("GET", path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func login(t *testing.T, srv *api.Server) services.TokenPair {
	t.Helper()
	w := postJSON(t, srv, "/api/v1/auth/login", map[string]string{"username": "admin", "password": testAdminPassword}, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var pair services.TokenPair
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &pair))
	return pair
}

func TestAuthLoginFlow(t *testing.T) {
	srv := newAuthServer(t)

	// Protected routes reject anonymous requests
	assert.Equal(t, http.StatusUnauthorized, getWithToken(srv, "/api/v1/clusters", "").Code)

	// Login works, including a password containing quotes and semicolons
	pair := login(t, srv)
	assert.NotEmpty(t, pair.AccessToken)
	assert.NotEmpty(t, pair.RefreshToken)
	assert.Equal(t, "admin", pair.User.Username)
	assert.Empty(t, pair.User.PasswordHash)

	// The access token opens protected routes
	assert.Equal(t, http.StatusOK, getWithToken(srv, "/api/v1/clusters", pair.AccessToken).Code)

	// A refresh token is not accepted as an access token
	assert.Equal(t, http.StatusUnauthorized, getWithToken(srv, "/api/v1/clusters", pair.RefreshToken).Code)
}

func TestAuthRejectsBadCredentials(t *testing.T) {
	srv := newAuthServer(t)

	for name, creds := range map[string]map[string]string{
		"wrong password": {"username": "admin", "password": "nope"},
		"unknown user":   {"username": "ghost", "password": testAdminPassword},
	} {
		w := postJSON(t, srv, "/api/v1/auth/login", creds, "")
		assert.Equal(t, http.StatusUnauthorized, w.Code, name)
		assert.Contains(t, w.Body.String(), "Invalid credentials", name)
	}

	assert.Equal(t, http.StatusBadRequest, postJSON(t, srv, "/api/v1/auth/login", map[string]string{"username": "admin"}, "").Code)
}

func TestAuthRefresh(t *testing.T) {
	srv := newAuthServer(t)
	pair := login(t, srv)

	// A refresh token yields a working new access token
	w := postJSON(t, srv, "/api/v1/auth/refresh", map[string]string{"refresh_token": pair.RefreshToken}, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var refreshed services.TokenPair
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &refreshed))
	assert.Equal(t, http.StatusOK, getWithToken(srv, "/api/v1/clusters", refreshed.AccessToken).Code)

	// An access token cannot be used to refresh
	w = postJSON(t, srv, "/api/v1/auth/refresh", map[string]string{"refresh_token": pair.AccessToken}, "")
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Garbage is rejected
	w = postJSON(t, srv, "/api/v1/auth/refresh", map[string]string{"refresh_token": "not-a-token"}, "")
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
