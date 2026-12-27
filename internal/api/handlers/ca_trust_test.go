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
	h := NewTrustHandler(svc, "", logger.Default())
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
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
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

func TestTrustQRUsesTheConfiguredAddress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, public, host, want string
		ok                       bool
	}{
		{"request host", "", "pi-03.local:8080", "http://pi-03.local:8080/trust", true},
		{"configured wins behind a proxy", "https://pi.home.arpa/", "10.0.0.2:8080", "https://pi.home.arpa/trust", true},
		{"bad configured value falls back", "javascript:alert(1)", "pi-03.local", "http://pi-03.local/trust", true},
		{"credentials are refused", "https://u:p@pi.home.arpa", "pi-03.local", "http://pi-03.local/trust", true},
		{"nothing usable", "", "a b", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewTrustHandler(nil, tc.public, logger.Default())
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/trust/qr.png", nil)
			c.Request.Host = tc.host
			got, ok := h.pageURL(c)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestTrustPageShowsAReplacementWithoutSayingWhy(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc := services.NewCAService(db, t.TempDir())
	_, err = svc.Init("Home CA")
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/trust", NewTrustHandler(svc, "", logger.Default()).Page)

	assert.NotContains(t, trustGet(r, "/trust", "", "").Body.String(), "being replaced")

	st, err := svc.StartReplacement("admin", services.ReplaceStolen)
	require.NoError(t, err)
	body := trustGet(r, "/trust", "", "").Body.String()
	assert.Contains(t, body, "being replaced")
	assert.Contains(t, body, st.NewFingerprint)
	assert.Contains(t, body, "which=next&amp;format=mobileconfig")
	assert.NotContains(t, body, "stolen", "the login-free page never says why")
	assert.NotContains(t, body, "theft")
	assert.NotContains(t, body, "PRIVATE KEY")

	_, err = svc.SwitchReplacement("admin")
	require.NoError(t, err)
	body = trustGet(r, "/trust", "", "").Body.String()
	assert.Contains(t, body, st.OldFingerprint, "the old root is named so it can be removed later")
	assert.Contains(t, body, "as soon as you are told")
	assert.NotContains(t, body, "keep the older one")
	assert.NotContains(t, body, "which=next", "once it signs, the current download is the new root")
}
