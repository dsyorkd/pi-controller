package handlers

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func TestCAHandlerFlow(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	h := NewCAHandler(services.NewCAService(db, t.TempDir()), nil, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/ca", h.Info)
	r.GET("/ca/certificate", h.Certificate)
	r.POST("/ca", h.Init)
	r.GET("/ca/requests", h.List)
	r.POST("/ca/requests", h.Submit)
	r.GET("/ca/requests/:id", h.Get)
	r.POST("/ca/requests/:id/approve", h.Approve)
	r.POST("/ca/requests/:id/deny", h.Deny)

	w := call(r, "GET", "/ca", "")
	assert.JSONEq(t, `{"exists":false}`, w.Body.String())
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/certificate", "").Code)

	assert.Equal(t, http.StatusOK, call(r, "POST", "/ca", "{}").Code)
	assert.Contains(t, call(r, "GET", "/ca/certificate", "").Body.String(), "BEGIN CERTIFICATE")

	key, _ := ca.NewKey()
	csr, _ := ca.NewCSR(key, "n")
	body, _ := json.Marshal(SubmitBody{CSR: string(csr), Label: "UI", Names: []string{"pi-03.fleet.lan"}, Usage: "server"})
	w = call(r, "POST", "/ca/requests", string(body))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var req ca.Request
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &req))
	assert.NotContains(t, w.Body.String(), "BEGIN CERTIFICATE REQUEST", "the CSR is not echoed")

	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/ca/requests", `{"csr":"junk","names":["a"]}`).Code)

	w = call(r, "POST", "/ca/requests/"+req.ID+"/approve", `{"ttl_days":30}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "BEGIN CERTIFICATE")
	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/ca/requests/"+req.ID+"/deny", `{}`).Code, "already decided")
	assert.Equal(t, http.StatusNotFound, call(r, "GET", "/ca/requests/nope", "").Code)
	assert.Equal(t, http.StatusOK, call(r, "GET", "/ca/requests", "").Code)
}
