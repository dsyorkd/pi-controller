package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func dnssdRouter(t *testing.T, members FleetMembers) *gin.Engine {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	unifi, err := services.NewUnifiService(db)
	require.NoError(t, err)
	h := NewDNSSDHandler(services.NewDNSSDService(db), unifi, members, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/dns-sd", h.Status)
	r.PUT("/dns-sd", h.Save)
	r.POST("/dns-sd/router/unifi", h.ApplyUnifi)
	return r
}

func call(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestDNSSDSaveAndStatus(t *testing.T) {
	r := dnssdRouter(t, fakeMembers{
		{Name: "pi-04", Address: "192.168.4.13", Online: true, Meta: fleet.Meta{Serves: true, APIPort: 8080}},
		{Name: "pi-05", Address: "192.168.4.14", Online: true},                                  // does not serve
		{Name: "pi-06", Address: "192.168.4.15", Online: false, Meta: fleet.Meta{Serves: true}}, // offline
	})
	assert.Equal(t, http.StatusBadRequest, call(r, http.MethodPut, "/dns-sd", `{"domain":"x.local"}`).Code, "mDNS domains are refused")

	w := call(r, http.MethodPut, "/dns-sd", `{"domain":"Fleet.Home.Arpa","serve":true}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = call(r, http.MethodGet, "/dns-sd", "")
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, `"domain":"fleet.home.arpa"`)
	assert.Contains(t, body, `"192.168.4.13"`, "serving, online nodes are offered as forwarders")
	assert.NotContains(t, body, `192.168.4.14`)
	assert.NotContains(t, body, `192.168.4.15`)
	assert.Contains(t, body, `"configured":false`, "UniFi is not connected")
}

func TestDNSSDRouterNeedsDomainAndPermission(t *testing.T) {
	r := dnssdRouter(t, nil)
	assert.Equal(t, http.StatusConflict, call(r, http.MethodPost, "/dns-sd/router/unifi", "").Code, "no domain yet")
	require.Equal(t, http.StatusOK, call(r, http.MethodPut, "/dns-sd", `{"domain":"fleet.home.arpa","serve":true}`).Code)
	w := call(r, http.MethodPost, "/dns-sd/router/unifi", "")
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "turned off")
}
