package handlers

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

const fakeExportedSecret = "exported-secret-for-the-test-only"

type fakeRotator struct {
	err      error
	started  rotation.StartOptions
	without  []string
	exporter string
	status   rotation.Status
}

func (f *fakeRotator) Start(o rotation.StartOptions) error { f.started = o; return f.err }
func (f *fakeRotator) Status() (rotation.Status, error)    { return f.status, f.err }
func (f *fakeRotator) Abort() error                        { return f.err }
func (f *fakeRotator) Without(ids ...string) error         { f.without = ids; return f.err }
func (f *fakeRotator) Export(who string) (string, int, error) {
	f.exporter = who
	if f.err != nil {
		return "", 0, f.err
	}
	return fakeExportedSecret, 2, nil
}

func rotationRouter(f *fakeRotator) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := NewSecretRotationHandler(f, logger.Default())
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.UsernameKey, "alice"); c.Next() })
	r.GET("/r", h.Status)
	r.POST("/r", h.Start)
	r.DELETE("/r", h.Abort)
	r.POST("/r/without", h.Without)
	r.POST("/export", h.Export)
	return r
}

func TestStartingAChangePassesWhoIsRevokedAndLeftOut(t *testing.T) {
	f := &fakeRotator{}
	r := rotationRouter(f)
	w := call(r, "POST", "/r", `{"revoke":["pi-c"],"without":["pi-d"]}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, []string{"pi-c"}, f.started.Revoke)
	assert.Equal(t, []string{"pi-d"}, f.started.Without)
}

func TestTheStatusShowsProgressAndNeverASecret(t *testing.T) {
	f := &fakeRotator{status: rotation.Status{Running: true, Epoch: 3, Phase: rotation.PhasePrepare, Members: []string{"pi-a", "pi-b"},
		Late: []string{"pi-b"}, Age: 25 * time.Hour, Overdue: true}}
	w := call(rotationRouter(f), "GET", "/r", "")
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, `"late":["pi-b"]`)
	assert.Contains(t, body, `"overdue":true`)
	assert.NotContains(t, strings.ToLower(body), "secret")

	w = call(rotationRouter(&fakeRotator{}), "GET", "/r", "")
	assert.JSONEq(t, `{"running":false}`, w.Body.String())
}

func TestEachFailureOfAChangeHasItsOwnAnswer(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
	}{
		{rotation.ErrNotLeader, http.StatusConflict},
		{rotation.ErrRunning, http.StatusConflict},
		{rotation.ErrNoRotation, http.StatusNotFound},
		{rotation.ErrTooLate, http.StatusConflict},
		{rotation.ErrStale, http.StatusConflict},
		{errors.New("pi-c has not published a key"), http.StatusBadRequest},
	} {
		r := rotationRouter(&fakeRotator{err: c.err})
		assert.Equal(t, c.code, call(r, "POST", "/r", `{}`).Code, c.err.Error())
		assert.Equal(t, c.code, call(r, "DELETE", "/r", "").Code, c.err.Error())
	}
	assert.Equal(t, http.StatusBadRequest, call(rotationRouter(&fakeRotator{}), "POST", "/r/without", `{"ids":[]}`).Code, "it needs somebody to drop")
}

func TestExportNamesTheAdminAndIsNotCached(t *testing.T) {
	f := &fakeRotator{}
	w := call(rotationRouter(f), "POST", "/export", `{}`)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "alice", f.exporter)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Contains(t, w.Body.String(), fakeExportedSecret)
}

func TestNothingIsExportedWhenTheAuditCannotBeWritten(t *testing.T) {
	w := call(rotationRouter(&fakeRotator{err: errors.New("disk full")}), "POST", "/export", `{}`)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), fakeExportedSecret)
}
