package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const rotationPassword = "correct-horse-battery"

type rotationEnv struct {
	srv *Server
	am  *middleware.AuthManager
	db  *storage.Database
}

func newRotationEnv(t *testing.T) *rotationEnv { return newRotationEnvWith(t, nil) }

// newRotationEnvWith is newRotationEnv with a change to the auth config, for example to trust a proxy.
func newRotationEnvWith(t *testing.T, tune func(*middleware.AuthConfig)) *rotationEnv {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ac := middleware.DefaultAuthConfig()
	if tune != nil {
		tune(ac)
	}
	am, err := middleware.NewAuthManager(ac, log)
	require.NoError(t, err)
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db, WithAuthManager(am))
	_, err = services.NewAuthService(db, am, log).EnsureAdmin(rotationPassword)
	require.NoError(t, err)
	return &rotationEnv{srv: srv, am: am, db: db}
}

func (e *rotationEnv) refresh(t *testing.T, token string) (int, string, string) {
	t.Helper()
	rec := post(e.srv, "POST", "/api/v1/auth/refresh", "", `{"refresh_token":"`+token+`"}`)
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Access, out.Refresh
}

func (e *rotationEnv) alive(access string) bool {
	return post(e.srv, "GET", "/api/v1/users", access, "").Code == http.StatusOK
}

func TestARefreshTokenWorksOnceAndIsReplacedByANewOne(t *testing.T) {
	e := newRotationEnv(t)
	_, r1 := loginToken(t, e.srv, "admin", rotationPassword)

	code, access, r2 := e.refresh(t, r1)
	require.Equal(t, http.StatusOK, code)
	assert.NotEqual(t, r1, r2, "every refresh hands out a new refresh token")
	assert.True(t, e.alive(access))

	code, _, r3 := e.refresh(t, r2)
	require.Equal(t, http.StatusOK, code)
	assert.NotEqual(t, r2, r3)
}

func TestAnOldRefreshTokenUsedAgainEndsTheWholeSession(t *testing.T) {
	old := services.SessionOverlap
	services.SessionOverlap = 10 * time.Millisecond
	t.Cleanup(func() { services.SessionOverlap = old })
	e := newRotationEnv(t)
	_, r1 := loginToken(t, e.srv, "admin", rotationPassword)
	code, access, r2 := e.refresh(t, r1)
	require.Equal(t, http.StatusOK, code)
	time.Sleep(50 * time.Millisecond)

	// Someone presents the token that was replaced: it was copied. The session ends for both holders.
	code, _, _ = e.refresh(t, r1)
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _, _ = e.refresh(t, r2)
	assert.Equal(t, http.StatusUnauthorized, code, "the newest token of that session is refused too")
	assert.False(t, e.alive(access), "and so is the access token it was handed")

	// A new sign-in is a new session and works.
	access, _ = loginToken(t, e.srv, "admin", rotationPassword)
	assert.True(t, e.alive(access))
}

func TestTwoTabsRefreshingTogetherBothKeepWorkingTokens(t *testing.T) {
	e := newRotationEnv(t)
	_, r1 := loginToken(t, e.srv, "admin", rotationPassword)

	code, _, rA := e.refresh(t, r1) // tab A
	require.Equal(t, http.StatusOK, code)
	code, accessB, rB := e.refresh(t, r1) // tab B, a moment later, with the token A just replaced
	require.Equal(t, http.StatusOK, code, "inside the overlap the old token still works once more")
	assert.True(t, e.alive(accessB))
	assert.Equal(t, http.StatusOK, mustCode(e.refresh(t, rA)), "A's new token works")
	_ = rB
}

func mustCode(code int, _, _ string) int { return code }

func TestSigningOutEndsOnlyThatSession(t *testing.T) {
	e := newRotationEnv(t)
	laptop, laptopRefresh := loginToken(t, e.srv, "admin", rotationPassword)
	phone, phoneRefresh := loginToken(t, e.srv, "admin", rotationPassword)

	assert.Equal(t, http.StatusNoContent, post(e.srv, "POST", "/api/v1/auth/logout", laptop, "").Code)
	assert.False(t, e.alive(laptop))
	assert.Equal(t, http.StatusUnauthorized, mustCode(e.refresh(t, laptopRefresh)))

	assert.True(t, e.alive(phone), "the phone stays signed in")
	assert.Equal(t, http.StatusOK, mustCode(e.refresh(t, phoneRefresh)))
}

func TestSigningOutEverywhereEndsEverySession(t *testing.T) {
	e := newRotationEnv(t)
	laptop, _ := loginToken(t, e.srv, "admin", rotationPassword)
	phone, phoneRefresh := loginToken(t, e.srv, "admin", rotationPassword)

	assert.Equal(t, http.StatusNoContent, post(e.srv, "POST", "/api/v1/auth/logout-all", laptop, "").Code)
	assert.False(t, e.alive(laptop))
	assert.False(t, e.alive(phone))
	assert.Equal(t, http.StatusUnauthorized, mustCode(e.refresh(t, phoneRefresh)))
}

// A token made before sessions existed names no session. It still works, and its next refresh starts one.
func TestATokenFromBeforeSessionsStillWorksAndJoinsThem(t *testing.T) {
	e := newRotationEnv(t)
	var user models.User
	require.NoError(t, e.db.DB().Where("username = ?", "admin").First(&user).Error)
	legacy, err := e.am.GenerateSessionToken("1", "admin", "admin", middleware.TokenTypeRefresh, user.TokenVersion)
	require.NoError(t, err)

	code, access, r2 := e.refresh(t, legacy)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, e.alive(access))
	var n int64
	require.NoError(t, e.db.DB().Model(&models.Session{}).Count(&n).Error)
	assert.EqualValues(t, 1, n, "the refresh started a session")
	assert.Equal(t, http.StatusOK, mustCode(e.refresh(t, r2)))
}
