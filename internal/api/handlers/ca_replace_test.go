package handlers

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func replaceRouter(t *testing.T) *gin.Engine {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	h := NewCAHandler(services.NewCAService(db, t.TempDir()), nil, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/ca", h.Init)
	r.GET("/ca/certificate", h.Certificate)
	r.GET("/ca/replacement", h.ReplaceStatus)
	r.POST("/ca/replacement", h.ReplaceStart)
	r.DELETE("/ca/replacement", h.ReplaceAbort)
	return r
}

func TestReplacementRoutesAndDownloads(t *testing.T) {
	r := replaceRouter(t)
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/replacement", "").Code, "no CA yet")
	require.Equal(t, http.StatusOK, call(r, "POST", "/ca", "{}").Code)
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/replacement", "").Code, "none under way")
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/certificate?which=next", "").Code, "no new root to hand out yet")

	w := call(r, "POST", "/ca/replacement", "{}")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"mode":"planned"`)
	assert.NotContains(t, w.Body.String(), "PRIVATE KEY")
	assert.Equal(t, http.StatusConflict, call(r, "POST", "/ca/replacement", "{}").Code, "only one at a time")
	assert.Equal(t, http.StatusOK, call(r, "GET", "/ca/replacement", "").Code)

	current := call(r, "GET", "/ca/certificate", "")
	next := call(r, "GET", "/ca/certificate?which=next", "")
	both := call(r, "GET", "/ca/certificate?which=both", "")
	require.Equal(t, http.StatusOK, next.Code)
	assert.NotEqual(t, current.Body.String(), next.Body.String())
	assert.Contains(t, next.Header().Get("Content-Disposition"), "pi-controller-ca-next.crt", "never replaces the current file on a device")
	assert.Contains(t, both.Header().Get("Content-Disposition"), "pi-controller-ca-both.crt")
	assert.Equal(t, 2, strings.Count(both.Body.String(), "BEGIN CERTIFICATE"))
	assert.Contains(t, both.Body.String(), strings.TrimSpace(current.Body.String()))
	assert.Contains(t, both.Body.String(), strings.TrimSpace(next.Body.String()))
	for _, body := range []string{current.Body.String(), next.Body.String(), both.Body.String()} {
		assert.NotContains(t, body, "PRIVATE KEY")
	}

	// A .cer or a profile holds one root: the next one downloads on its own, and both at once is refused.
	assert.Equal(t, http.StatusOK, call(r, "GET", "/ca/certificate?which=next&format=der", "").Code)
	assert.Contains(t, call(r, "GET", "/ca/certificate?which=next&format=mobileconfig", "").Body.String(), "com.apple.security.root")
	assert.Equal(t, http.StatusBadRequest, call(r, "GET", "/ca/certificate?which=both&format=der", "").Code)
	assert.Equal(t, http.StatusBadRequest, call(r, "GET", "/ca/certificate?which=old", "").Code)

	assert.Equal(t, http.StatusNoContent, call(r, "DELETE", "/ca/replacement", "").Code)
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/certificate?which=next", "").Code)
	assert.Equal(t, http.StatusNotFound, call(r, "DELETE", "/ca/replacement", "").Code)
}

func TestReplacementStolenModeAndMalformedBody(t *testing.T) {
	r := replaceRouter(t)
	require.Equal(t, http.StatusOK, call(r, "POST", "/ca", "{}").Code)
	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/ca/replacement", `{"stolen":"yes"`).Code, "a typo must not start a planned one")
	w := call(r, "POST", "/ca/replacement", `{"stolen":true}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"mode":"stolen"`)
}
