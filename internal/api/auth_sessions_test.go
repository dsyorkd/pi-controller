package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func loginToken(t *testing.T, srv *Server, user, pw string) (access, refresh string) {
	t.Helper()
	rec := post(srv, "POST", "/api/v1/auth/login", "", `{"username":"`+user+`","password":"`+pw+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Access, out.Refresh
}

func TestLogoutPasswordChangeAndUsersOverHTTP(t *testing.T) {
	srv, svc := plainAuthServer(t)
	_, err := svc.EnsureAdmin("correct-horse-battery")
	require.NoError(t, err)

	access, refresh := loginToken(t, srv, "admin", "correct-horse-battery")
	assert.Equal(t, http.StatusOK, post(srv, "GET", "/api/v1/users", access, "").Code)

	// Wrong current password is refused without ending the session.
	rec := post(srv, "POST", "/api/v1/auth/password", access, `{"current_password":"nope","new_password":"another-long-password"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, http.StatusOK, post(srv, "GET", "/api/v1/users", access, "").Code)

	rec = post(srv, "POST", "/api/v1/auth/password", access, `{"current_password":"correct-horse-battery","new_password":"another-long-password"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, http.StatusUnauthorized, post(srv, "GET", "/api/v1/users", access, "").Code, "old token ends with the password")
	assert.Equal(t, http.StatusUnauthorized, post(srv, "POST", "/api/v1/auth/refresh", "", `{"refresh_token":"`+refresh+`"}`).Code)

	access, _ = loginToken(t, srv, "admin", "another-long-password")
	assert.Equal(t, http.StatusNoContent, post(srv, "POST", "/api/v1/auth/logout", access, "").Code)
	assert.Equal(t, http.StatusUnauthorized, post(srv, "GET", "/api/v1/users", access, "").Code)
}

// plainAuthServer is a server with accounts stored locally, not replicated.
func plainAuthServer(t *testing.T) (*Server, *services.AuthService) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db, WithAuthManager(am))
	return srv, services.NewAuthService(db, am, log)
}

func TestUserRoutesAreForAdmins(t *testing.T) {
	srv, am, _ := enrolServer(t)
	viewer, err := am.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, post(srv, "GET", "/api/v1/users", viewer, "").Code)
	assert.Equal(t, http.StatusForbidden, post(srv, "POST", "/api/v1/users", viewer, `{"username":"x","password":"long-enough-pw","role":"admin"}`).Code)
}

func TestANodeThatHasNotCaughtUpAnswers503ToSignInAndSessions(t *testing.T) {
	srv, svc := plainAuthServer(t)
	_, err := svc.EnsureAdmin("correct-horse-battery")
	require.NoError(t, err)
	access, refresh := loginToken(t, srv, "admin", "correct-horse-battery")

	behind := true
	srv.authManager.SetReady(func() bool { return !behind })
	login := `{"username":"admin","password":"correct-horse-battery"}`

	rec := post(srv, "POST", "/api/v1/auth/login", "", login)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "5", rec.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusServiceUnavailable, post(srv, "POST", "/api/v1/auth/refresh", "", `{"refresh_token":"`+refresh+`"}`).Code)
	assert.Equal(t, http.StatusServiceUnavailable, post(srv, "GET", "/api/v1/users", access, "").Code, "a valid token is not trusted yet")

	behind = false
	assert.Equal(t, http.StatusOK, post(srv, "POST", "/api/v1/auth/login", "", login).Code)
	assert.Equal(t, http.StatusOK, post(srv, "GET", "/api/v1/users", access, "").Code)
}
