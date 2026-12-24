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

func TestHolderEndpointsWarnAboutAOneHolderFleetAndNeedTheFingerprint(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	mk := func(id string, first bool) *services.CAService {
		dir := t.TempDir()
		s := services.NewCAService(db, dir)
		s.SetJoiner(!first)
		require.NoError(t, s.EnableHolderKeys(id, filepath.Join(dir, "holder"), true))
		return s
	}
	a := mk("pi-a", true)
	_, err = a.Init("test fleet")
	require.NoError(t, err)
	b := mk("pi-b", false)
	fp, err := b.LocalHolderFingerprint()
	require.NoError(t, err)

	h := NewCAHolderHandler(a, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/h", h.List)
	r.POST("/h", h.Add)
	r.DELETE("/h/:id", h.Remove)

	var rep services.HolderReport
	w := call(r, "GET", "/h", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rep))
	assert.Equal(t, []string{"pi-a"}, rep.Holders)
	assert.Contains(t, rep.Warnings, services.WarnOneHolder)
	require.Len(t, rep.Candidates, 1)
	assert.Equal(t, "pi-b", rep.Candidates[0].ID)
	assert.Equal(t, fp, rep.Candidates[0].Fingerprint, "what the fleet shows is what pi-b shows")

	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/h", `{"id":"pi-b"}`).Code, "the fingerprint is required")
	assert.Equal(t, http.StatusBadRequest, call(r, "POST", "/h", `{"id":"pi-b","fingerprint":"00:11"}`).Code, "and has to match")
	w = call(r, "POST", "/h", `{"id":"pi-b","fingerprint":"`+fp+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rep))
	assert.Equal(t, []string{"pi-a", "pi-b"}, rep.Holders)
	assert.Empty(t, rep.Warnings, "two holders is no longer a risk")

	// A node that is not a holder says who is.
	c := mk("pi-c", false)
	hc := NewCAHolderHandler(c, logger.Default())
	rc := gin.New()
	rc.POST("/h", hc.Add)
	w = call(rc, "POST", "/h", `{"id":"pi-b","fingerprint":"`+fp+`"}`)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "pi-a")

	assert.Equal(t, http.StatusOK, call(r, "DELETE", "/h/pi-b", "").Code)
	assert.Equal(t, http.StatusConflict, call(r, "DELETE", "/h/pi-a", "").Code, "the last holder stays")
}

func TestHolderEndpointsWithTheSettingOffAnswer409AndChangeNothing(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "t.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	off := services.NewCAService(db, t.TempDir())

	h := NewCAHolderHandler(off, logger.Default())
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/h", h.Add)
	r.DELETE("/h/:id", h.Remove)

	w := call(r, "POST", "/h", `{"id":"pi-b","fingerprint":"AA:BB"}`)
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "holder keys are off")
	w = call(r, "DELETE", "/h/pi-b", "")
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "holder keys are off")
}
