package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func trustGet(r http.Handler, path, ua, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("User-Agent", ua)
	if host != "" {
		req.Host = host
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestTrustPage(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc := services.NewCAService(db, t.TempDir())
	h := NewTrustHandler(svc, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/trust", h.Page)
	r.GET("/trust/qr.png", h.QR)

	// No CA yet: a plain message, no downloads.
	w := trustGet(r, "/trust", "", "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "no certificate authority yet")
	assert.NotContains(t, w.Body.String(), "fingerprint")

	root, err := svc.Init("Home CA")
	require.NoError(t, err)

	iphone := "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X)"
	w = trustGet(r, "/trust", iphone, "")
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, root.Fingerprint())
	assert.Contains(t, body, "Home CA")
	assert.Contains(t, body, "format=mobileconfig")
	assert.Contains(t, body, "looks like your device")
	// The page is public: it must not carry any private key material or scripts.
	assert.NotContains(t, body, "PRIVATE KEY")
	assert.NotContains(t, body, "<script")
	assert.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'none'")
	assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))

	// A Windows browser gets its own card highlighted, once.
	win := trustGet(r, "/trust", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)", "").Body.String()
	assert.Equal(t, 1, countOf(win, "looks like your device"))

	// QR code is a PNG for this page's own address, and refuses a hostile Host.
	w = trustGet(r, "/trust/qr.png", "", "pi-03.local:8080")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "image/png", w.Header().Get("Content-Type"))
	assert.Equal(t, "\x89PNG", w.Body.String()[:4])
	assert.Equal(t, http.StatusBadRequest, trustGet(r, "/trust/qr.png", "", "a b/<x>").Code)
}

func countOf(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}
