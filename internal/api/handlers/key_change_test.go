package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

type fakeKeys struct {
	now    *bool
	err    error
	status keychange.Status
	ids    []string
}

func (f *fakeKeys) Start(now bool) error              { f.now = &now; return f.err }
func (f *fakeKeys) Status() (keychange.Status, error) { return f.status, f.err }
func (f *fakeKeys) Abort() error                      { return f.err }
func (f *fakeKeys) Without(ids ...string) error       { f.ids = ids; return f.err }

func keyCall(t *testing.T, f *fakeKeys, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewKeyChangeHandler(f, logger.Default())
	r := gin.New()
	r.GET("/k", h.Status)
	r.POST("/k", h.Start)
	r.DELETE("/k", h.Abort)
	r.POST("/k/without", h.Without)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestTheSigningKeyChangeStartsGentlyOrNow(t *testing.T) {
	f := &fakeKeys{}
	require.Equal(t, http.StatusOK, keyCall(t, f, http.MethodPost, "/k", "").Code)
	require.NotNil(t, f.now)
	assert.False(t, *f.now, "no body means the old key stays accepted until the end")
	f.now = nil
	require.Equal(t, http.StatusOK, keyCall(t, f, http.MethodPost, "/k", `{"now":true}`).Code)
	assert.True(t, *f.now)
}

func TestTheSigningKeyStatusSaysWhenTheOldKeyStopsAndNeverShowsAKey(t *testing.T) {
	f := &fakeKeys{status: keychange.Status{Running: true, Phase: keychange.PhaseSwitch, Members: []string{"a", "b"}, Late: []string{"b"}, Age: 30 * time.Hour, Overdue: true}}
	body := keyCall(t, f, http.MethodGet, "/k", "").Body.String()
	assert.Contains(t, body, `"old_key_until":"the change finishes`)
	assert.Contains(t, body, `"late":["b"]`)
	assert.Contains(t, body, `"overdue":true`)
	f.status.Now = true
	assert.Contains(t, keyCall(t, f, http.MethodGet, "/k", "").Body.String(), "the switch")
	assert.Contains(t, keyCall(t, &fakeKeys{}, http.MethodGet, "/k", "").Body.String(), `"running":false`)
}

func TestTheSigningKeyChangeErrorsAreToldApart(t *testing.T) {
	for err, want := range map[error]int{
		keychange.ErrNotLeader: http.StatusConflict,
		keychange.ErrRunning:   http.StatusConflict,
		keychange.ErrNoChange:  http.StatusNotFound,
		keychange.ErrTooLate:   http.StatusConflict,
		keychange.ErrStale:     http.StatusConflict,
		assert.AnError:         http.StatusBadRequest,
	} {
		assert.Equal(t, want, keyCall(t, &fakeKeys{err: err}, http.MethodDelete, "/k", "").Code, err.Error())
	}
	f := &fakeKeys{}
	require.Equal(t, http.StatusOK, keyCall(t, f, http.MethodPost, "/k/without", `{"ids":["pi-9"]}`).Code)
	assert.Equal(t, []string{"pi-9"}, f.ids)
	assert.Equal(t, http.StatusBadRequest, keyCall(t, f, http.MethodPost, "/k/without", `{}`).Code)
}

func TestTheStoredKeyStatusSaysNobodySignsInAgainAndNeverShowsAKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := &fakeKeys{status: keychange.Status{Running: true, Phase: keychange.PhaseReseal, Members: []string{"a", "b"}, Late: []string{"b"}}}
	h := NewStoredKeyChangeHandler(f, logger.Default())
	r := gin.New()
	r.GET("/k", h.Status)
	r.POST("/k", h.Start)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/k", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"phase":"reseal"`)
	assert.Contains(t, w.Body.String(), "nobody has to sign in again")
	assert.Contains(t, w.Body.String(), `"late":["b"]`)

	f.err = assert.AnError
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/k", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code, "a refusal (for example a member that cannot read v2) is said as it is")
	assert.Contains(t, w.Body.String(), assert.AnError.Error())
}
