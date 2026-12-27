package handlers

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func TestIssueAndExpiryList(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc := services.NewCAService(db, t.TempDir())
	h := NewCAHandler(svc, nil, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/ca/issue", h.Issue)
	r.GET("/ca/issued", h.Issued)
	_, err = svc.Init("Home CA")
	require.NoError(t, err)

	// With nothing issued the list is an empty array, not null: the page maps over it.
	w := call(r, "GET", "/ca/issued", "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"certificates":[]`)

	w = call(r, "POST", "/ca/issue", `{"label":"Grafana","names":["grafana.home.arpa"],"ttl_days":90}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var got struct {
		Cert      string `json:"cert"`
		FullChain string `json:"full_chain"`
		Key       string `json:"key"`
		NotAfter  string `json:"not_after"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Contains(t, got.Key, "PRIVATE KEY")
	assert.Contains(t, got.FullChain, got.Cert)

	// Listing shows the certificate and its expiry, never a key.
	w = call(r, "GET", "/ca/issued", "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Grafana")
	assert.Contains(t, w.Body.String(), `"warn_days":30`)
	assert.NotContains(t, w.Body.String(), "PRIVATE KEY")

	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/ca/issue", `{"label":"x","names":["a.lan"],"ttl_days":9999}`).Code)
	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/ca/issue", `{"label":"x","names":["www.example.com"]}`).Code)
}
