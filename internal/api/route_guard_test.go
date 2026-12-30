package api

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// publicRoutes are the only routes anyone may call without signing in. A new
// route that is not on this list must sit behind authentication; adding one here
// is a decision a reviewer should see.
var publicRoutes = map[string]bool{
	"GET /health": true, "GET /ready": true, "GET /live": true, "GET /version": true,
	"POST /api/v1/auth/login": true, "POST /api/v1/auth/refresh": true, "POST /api/v1/auth/signout": true,
	"POST /api/v1/join": true, "POST /api/v1/join-requests": true, "POST /api/v1/join-requests/poll": true,
	"POST /api/v1/fleet/enrol": true,
	// The CA's public certificate is public on purpose: it is what a device is told to trust.
	"GET /api/v1/ca": true, "GET /api/v1/ca/certificate": true,
}

// viewerMayWrite are the write routes a read-only account may still call: they
// act on that account's own session or password.
var viewerMayWrite = map[string]bool{
	"POST /api/v1/auth/logout": true, "POST /api/v1/auth/logout-all": true, "POST /api/v1/auth/password": true,
	// Reads that use POST because they take a body; both are registered at viewer level.
	"POST /api/v1/network/suggest": true, "POST /api/v1/gpio/:id/read": true,
}

var pathParam = regexp.MustCompile(`:[A-Za-z_]+`)

// TestEveryRouteIsGuarded walks every route the server registers. Without a
// token it must answer 401 (unless it is public on purpose), and a viewer's
// token must not get through to a route that changes anything. It catches the
// new route that was added without its auth or role check.
func TestEveryRouteIsGuarded(t *testing.T) {
	plain, _ := plainAuthServer(t)
	require.NoError(t, plain.database.DB().Create(&models.User{ID: 2, Username: "viewer", PasswordHash: "x", Role: "viewer"}).Error)
	// The second server has the CA and fleet enrolment switched on, so their routes are registered too.
	full, _, _ := enrolServer(t)
	for name, srv := range map[string]*Server{"plain": plain, "with CA and fleet": full} {
		t.Run(name, func(t *testing.T) { checkRoutesGuarded(t, srv) })
	}
}

func checkRoutesGuarded(t *testing.T, srv *Server) {
	viewer, err := srv.authManager.GenerateSessionToken("2", "viewer", "viewer", "access", 0)
	require.NoError(t, err)
	routes := srv.Router().Routes()
	require.Greater(t, len(routes), 100, "the route list looks empty; this test would pass for nothing")
	for n, r := range routes {
		key := r.Method + " " + r.Path
		if !strings.HasPrefix(r.Path, "/api/") || publicRoutes[key] {
			continue
		}
		path := pathParam.ReplaceAllString(r.Path, "1")
		path = strings.ReplaceAll(path, "*filepath", "x")
		if rec := guardCall(srv, n, r.Method, path, ""); rec.Code != http.StatusUnauthorized {
			assert.Failf(t, "route answers without a token", "%s answered %d, want 401", key, rec.Code)
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || viewerMayWrite[key] {
			continue
		}
		if rec := guardCall(srv, n, r.Method, path, viewer); rec.Code != http.StatusForbidden {
			assert.Failf(t, "a read-only account reached a write route", "%s answered %d, want 403", key, rec.Code)
		}
	}
}

// guardCall sends one request from an address of its own, so the per-address
// rate limit cannot answer 429 in place of the check being tested.
func guardCall(srv *Server, n int, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:1234", n/250, n%250, len(token)%250)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}
