package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

type fakePins struct {
	st  PinStatus
	err error
}

func (f *fakePins) Status() (PinStatus, error) { return f.st, nil }
func (f *fakePins) Require() error             { return f.err }

func pinCall(f *fakePins, method string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	h := NewNodePinHandler(f, logger.Default())
	r := gin.New()
	r.GET("/p", h.Status)
	r.POST("/p", h.Require)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, "/p", nil))
	return w
}

func TestThePinRoutesShowWhoHasAPinAndRefuseToRequireTooEarly(t *testing.T) {
	f := &fakePins{st: PinStatus{Pinned: []services.PinInfo{{ID: "a", Fingerprint: "aa:bb", By: "enrol"}}, Missing: []string{"b"}}}
	w := pinCall(f, http.MethodGet)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"missing":["b"]`)
	assert.Contains(t, w.Body.String(), `"fingerprint":"aa:bb"`)
	assert.Contains(t, w.Body.String(), `"by":"enrol"`)

	f.err = services.ErrPinsMissing
	w = pinCall(f, http.MethodPost)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "pins its own key")

	f.err = replicated.ErrNotLeader{Leader: "pi-03"}
	w = pinCall(f, http.MethodPost)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "pi-03")

	f.err = nil
	assert.Equal(t, http.StatusOK, pinCall(f, http.MethodPost).Code)
}
