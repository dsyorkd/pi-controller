package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/metricshistory"
)

func TestMetricsHistoryNode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t0 := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	store := metricshistory.New(t0)
	for i := 0; i < 3; i++ {
		r := metricshistory.NewReading(t0.Add(time.Duration(i) * time.Minute))
		r.Set(0, float64(10*(i+1)))
		r.Set(2, 50) // disk
		store.Add(7, r)
	}
	h := NewMetricsHistoryHandler(store)
	h.now = func() time.Time { return t0.Add(10 * time.Minute) }
	r := gin.New()
	r.GET("/nodes/:id/metrics/history", h.Node)
	asViewer := gin.New()
	asViewer.Use(func(c *gin.Context) { c.Set(middleware.UserRoleKey, "viewer") })
	asViewer.GET("/nodes/:id/metrics/history", h.Node)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	w := get("/nodes/7/metrics/history?seconds=3600")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got metricshistory.History
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Series["cpu"]) != 2 || !got.Since.Equal(t0) || got.IntervalSeconds != 60 {
		t.Fatalf("unexpected history: %+v", got)
	}
	vw := httptest.NewRecorder()
	asViewer.ServeHTTP(vw, httptest.NewRequest(http.MethodGet, "/nodes/7/metrics/history", nil))
	var seen metricshistory.History
	if err := json.Unmarshal(vw.Body.Bytes(), &seen); err != nil {
		t.Fatal(err)
	}
	if len(seen.Series["cpu"]) == 0 || len(seen.Series["disk"]) != 0 {
		t.Fatalf("a viewer gets what live metrics show (cpu) but not disk, temperature or load: %v", seen.Series)
	}
	if len(got.Series["disk"]) == 0 {
		t.Fatalf("an operator, or no sign-in at all, gets every series: %v", got.Series)
	}
	if w := get("/nodes/7/metrics/history?seconds=-5"); w.Code != http.StatusBadRequest {
		t.Fatalf("a negative range must be refused, got %d", w.Code)
	}
	if w := get("/nodes/x/metrics/history"); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad id must be refused, got %d", w.Code)
	}
	if w := get("/nodes/99/metrics/history"); w.Code != http.StatusOK {
		t.Fatalf("a node with no history answers with an empty series, got %d", w.Code)
	}
}

func TestMetricsHistoryFleet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t0 := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	store := metricshistory.New(t0)
	for _, node := range []uint{1, 2} {
		for i := 0; i < 3; i++ {
			r := metricshistory.NewReading(t0.Add(time.Duration(i) * time.Minute))
			r.Set(0, float64(node)*10)
			r.Set(2, 50)
			store.Add(node, r)
		}
	}
	h := NewMetricsHistoryHandler(store)
	h.now = func() time.Time { return t0.Add(10 * time.Minute) }
	serve := func(role string, path string) (int, metricshistory.History) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if role != "" {
				c.Set(middleware.UserRoleKey, role)
			}
		})
		r.GET("/metrics/history", h.Fleet)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		var out metricshistory.History
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, op := serve("operator", "/metrics/history")
	if code != http.StatusOK || len(op.Series["cpu"]) != 2 || op.Series["cpu"][0].V != 15 || len(op.Series["disk"]) == 0 {
		t.Fatalf("an operator gets the fleet average (15) with disk: %d %+v", code, op.Series)
	}
	if n := op.Series["nodes"]; len(n) != 2 || n[0].V != 2 {
		t.Fatalf("the fleet answer says how many nodes each point averages: %v", n)
	}
	if _, v := serve("viewer", "/metrics/history"); len(v.Series["cpu"]) == 0 || len(v.Series["disk"]) != 0 {
		t.Fatalf("a viewer gets cpu but not disk: %v", v.Series)
	}
	if code, _ := serve("operator", "/metrics/history?seconds=0"); code != http.StatusBadRequest {
		t.Fatalf("a zero range must be refused, got %d", code)
	}
}
