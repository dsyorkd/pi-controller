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
	assert.Contains(t, call(r, "GET", "/ca", "").Body.String(), `"limited":true`, "a root made now has name limits")
	assert.Contains(t, call(r, "GET", "/ca/certificate", "").Body.String(), "BEGIN CERTIFICATE")

	// Other formats, each with a file name a phone or computer recognises.
	for format, want := range map[string]string{
		"der": "pi-controller-ca.cer", "mobileconfig": "pi-controller-ca.mobileconfig",
		"chain": "pi-controller-ca-chain.pem", "pem": "pi-controller-ca.crt",
	} {
		w := call(r, "GET", "/ca/certificate?format="+format, "")
		require.Equal(t, http.StatusOK, w.Code, format)
		assert.Contains(t, w.Header().Get("Content-Disposition"), want, format)
		assert.NotContains(t, w.Body.String(), "PRIVATE KEY", format)
	}
	assert.Contains(t, call(r, "GET", "/ca/certificate?format=mobileconfig", "").Body.String(), "com.apple.security.root")
	assert.Equal(t, http.StatusBadRequest, call(r, "GET", "/ca/certificate?format=zip", "").Code)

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

// A body that is not valid JSON is refused instead of being read as an empty one, so a typo in ttl_days never
// approves with the default lifetime. A body left out entirely is still fine.
func TestCAHandlerRefusesAMalformedBody(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	h := NewCAHandler(services.NewCAService(db, t.TempDir()), nil, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/ca", h.Init)
	r.POST("/ca/requests/:id/approve", h.Approve)
	r.POST("/ca/requests/:id/deny", h.Deny)

	for path, wrongType := range map[string]string{
		"/ca":                    `{"name":5}`,
		"/ca/requests/x/approve": `{"ttl_days":"thirty"}`,
		"/ca/requests/x/deny":    `{"reason":5}`,
	} {
		w := call(r, "POST", path, `{"ttl_days":`)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
		assert.Contains(t, w.Body.String(), "not valid JSON", path)
		assert.Equal(t, http.StatusBadRequest, call(r, "POST", path, wrongType).Code, path+" with the wrong type")
	}
	assert.Equal(t, http.StatusOK, call(r, "POST", "/ca", "").Code, "an empty body creates the CA")
}

func TestClusterCAEnableRefusesAMalformedBody(t *testing.T) {
	h := NewClusterCAHandler(&services.ClusterCAService{}, nil, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/clusters/:id/ca", h.Enable)

	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/clusters/1/ca", `{"domains":`).Code)
	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/clusters/1/ca", `{"domains":"apps.lab.home.arpa"}`).Code, "domains must be a list")
}

// The CA's public answer says whether the root has name limits and which. A root made before limits existed has none,
// and the answer must say so plainly: that is the case where a stolen key could sign for any site.
func TestCAInfoSaysWhatTheRootMayName(t *testing.T) {
	limited, err := ca.NewConstrained(t.TempDir(), "limited", ca.DefaultConstraints())
	require.NoError(t, err)
	got := caInfo(limited)["name_limits"].(nameLimits)
	assert.True(t, got.Limited)
	assert.Contains(t, got.Domains, "home.arpa")
	assert.Contains(t, got.Ranges, "192.168.0.0/16")

	open, err := ca.New(t.TempDir(), "open")
	require.NoError(t, err)
	got = caInfo(open)["name_limits"].(nameLimits)
	assert.False(t, got.Limited)
	assert.Empty(t, got.Domains)
	assert.Empty(t, got.Ranges)

	b, err := json.Marshal(caInfo(open))
	require.NoError(t, err)
	assert.Contains(t, string(b), `"domains":[]`, "an empty list, never null")
	assert.NotContains(t, string(b), "PRIVATE KEY")
}
