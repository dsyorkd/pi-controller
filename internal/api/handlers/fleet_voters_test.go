package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

type fakeVoters struct {
	err    error
	voter  string
	follow string
}

func (f *fakeVoters) RemoveServer(string) error      { return f.err }
func (f *fakeVoters) AddVoter(id, _ string) error    { f.voter = id; return f.err }
func (f *fakeVoters) AddNonvoter(id, _ string) error { f.follow = id; return f.err }

func admit(t *testing.T, v VoterAdmitter, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/fleet/voters", NewVoterHandler(v, logger.Default()).Admit)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/fleet/voters", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestAdmitAddsAVoterOrAFollower(t *testing.T) {
	f := &fakeVoters{}
	assert.Equal(t, http.StatusOK, admit(t, f, `{"id":"pi-04","addr":"10.0.0.4:7947"}`).Code)
	assert.Equal(t, "pi-04", f.voter)
	assert.Equal(t, http.StatusOK, admit(t, f, `{"id":"pi-zero","addr":"10.0.0.9:7947","voter":false}`).Code)
	assert.Equal(t, "pi-zero", f.follow)
}

func TestAdmitNeedsAnIDAndAddress(t *testing.T) {
	assert.Equal(t, http.StatusBadRequest, admit(t, &fakeVoters{}, `{"id":"pi-04"}`).Code)
}

func TestAdmitOnAFollowerPointsToTheLeader(t *testing.T) {
	w := admit(t, &fakeVoters{err: replicated.ErrNotLeader{Leader: "10.0.0.3:7947"}}, `{"id":"pi-04","addr":"10.0.0.4:7947"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "10.0.0.3:7947")
}
