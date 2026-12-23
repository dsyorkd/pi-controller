package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func corsRouter(allowed []string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS(allowed))
	r.GET("/x", func(c *gin.Context) { c.String(200, "ok") })
	return r
}

func TestCORSDoesNotEchoUnlistedOrigins(t *testing.T) {
	r := corsRouter([]string{"https://ui.example.lan:5173"})
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("an unlisted origin was allowed: %q", got)
	}
	if w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("credentials were allowed for an unlisted origin")
	}
}

func TestCORSAllowsListedOriginsOnly(t *testing.T) {
	r := corsRouter([]string{"https://ui.example.lan:5173/"})
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://ui.example.lan:5173")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://ui.example.lan:5173" {
		t.Fatalf("listed origin not allowed: %q", got)
	}
}

func TestCORSPreflightRefusedForUnlistedOrigin(t *testing.T) {
	r := corsRouter(nil)
	req := httptest.NewRequest("OPTIONS", "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("preflight from an unlisted origin got %d", w.Code)
	}
}

func bodyRouter(max int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(BodyLimit(max))
	r.POST("/x", func(c *gin.Context) {
		if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
			c.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		}
		c.String(200, "ok")
	})
	return r
}

func TestBodyLimitRefusesDeclaredAndStreamedOversize(t *testing.T) {
	r := bodyRouter(1024)

	// Declared too large.
	req := httptest.NewRequest("POST", "/x", strings.NewReader(strings.Repeat("a", 2048)))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared oversize got %d", w.Code)
	}

	// Chunked (unknown length), no JSON content type: still cut off.
	req = httptest.NewRequest("POST", "/x", io.NopCloser(strings.NewReader(strings.Repeat("a", 4096))))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/octet-stream")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("streamed oversize got %d", w.Code)
	}

	// Within the limit passes.
	req = httptest.NewRequest("POST", "/x", strings.NewReader("small"))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("small body got %d", w.Code)
	}
}
