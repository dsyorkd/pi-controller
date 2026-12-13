package webui

import (
	"net/http"
	"net/http/httptest"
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
