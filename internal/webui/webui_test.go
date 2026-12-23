package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
)

func serve(t *testing.T, assets fstest.MapFS, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.NoRoute(Handler(assets))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func built() fstest.MapFS {
	return fstest.MapFS{
		"index.html":        {Data: []byte("<html>shell</html>")},
		"assets/app-abc.js": {Data: []byte("console.log(1)")},
	}
}

func TestServesIndexAndAssets(t *testing.T) {
	w := serve(t, built(), http.MethodGet, "/")
	if w.Code != 200 || w.Body.String() != "<html>shell</html>" {
		t.Fatalf("index: %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("index must be no-cache, got %q", w.Header().Get("Cache-Control"))
	}
	w = serve(t, built(), http.MethodGet, "/assets/app-abc.js")
	if w.Code != 200 || w.Body.String() != "console.log(1)" {
		t.Fatalf("asset: %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") == "" {
		t.Error("fingerprinted assets should be cached")
	}
}

func TestClientRouteFallsBackToIndex(t *testing.T) {
	for _, p := range []string{"/nodes", "/nodes/42", "/clusters/new"} {
		w := serve(t, built(), http.MethodGet, p)
		if w.Code != 200 || w.Body.String() != "<html>shell</html>" {
			t.Errorf("%s: %d %q", p, w.Code, w.Body.String())
		}
	}
}

func TestMissingAssetIsNotFound(t *testing.T) {
	if w := serve(t, built(), http.MethodGet, "/assets/gone.js"); w.Code != 404 {
		t.Errorf("missing asset: %d", w.Code)
	}
}

func TestAPIPathsAndWritesAreNotFound(t *testing.T) {
	for _, p := range []string{"/api/v1/nope", "/health/x", "/download/other", "/install.sh/x"} {
		if w := serve(t, built(), http.MethodGet, p); w.Code != 404 || w.Body.String() == "<html>shell</html>" {
			t.Errorf("%s: %d %q", p, w.Code, w.Body.String())
		}
	}
	if w := serve(t, built(), http.MethodPost, "/nodes"); w.Code != 404 {
		t.Errorf("POST: %d", w.Code)
	}
}

func TestNotBundled(t *testing.T) {
	if Available(fstest.MapFS{}) {
		t.Fatal("empty fs must not be available")
	}
	w := serve(t, fstest.MapFS{}, http.MethodGet, "/")
	if w.Code != 404 || w.Body.Len() == 0 {
		t.Errorf("unbundled: %d %q", w.Code, w.Body.String())
	}
}

func TestIsAPIPath(t *testing.T) {
	yes := []string{"/api/v1/nodes", "/health", "/ready", "/install.sh", "/download/pi-linux-arm64"}
	no := []string{"/", "/nodes", "/healthy", "/apiary", "/assets/a.js"}
	for _, p := range yes {
		if !IsAPIPath(p) {
			t.Errorf("%s should be API", p)
		}
	}
	for _, p := range no {
		if IsAPIPath(p) {
			t.Errorf("%s should not be API", p)
		}
	}
}

func bigAsset() fstest.MapFS {
	body := []byte(strings.Repeat("function f(){return 1}\n", 200))
	return fstest.MapFS{
		"index.html":        {Data: []byte("<html>shell</html>")},
		"assets/app-abc.js": {Data: body},
	}
}

func TestTextAssetsAreSentCompressedWhenAsked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.NoRoute(Handler(bigAsset()))
	req := httptest.NewRequest(http.MethodGet, "/assets/app-abc.js", nil)
	req.Header.Set("Accept-Encoding", "br, gzip;q=0.8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("not compressed: %v", w.Header())
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	if string(raw) != strings.Repeat("function f(){return 1}\n", 200) {
		t.Fatal("decompressed body differs")
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("content type %q", ct)
	}

	// Without the header, or with gzip refused, it is sent as is.
	for _, enc := range []string{"", "identity", "gzip;q=0"} {
		req := httptest.NewRequest(http.MethodGet, "/assets/app-abc.js", nil)
		if enc != "" {
			req.Header.Set("Accept-Encoding", enc)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%q: compressed anyway", enc)
		}
	}
}

func TestHeadRequestsGetHeadersOnly(t *testing.T) {
	w := serve(t, built(), http.MethodHead, "/")
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("HEAD /: %d with %d body bytes", w.Code, w.Body.Len())
	}
}
