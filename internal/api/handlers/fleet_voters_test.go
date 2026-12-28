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
	removed bool
	err     error
	voter   string
	follow  string
}

func (f *fakeVoters) RemoveServer(string) error      { f.removed = true; return f.err }
func (f *fakeVoters) AddVoter(id, _ string) error    { f.voter = id; return f.err }
func (f *fakeVoters) AddNonvoter(id, _ string) error { f.follow = id; return f.err }

func admit(t *testing.T, v VoterAdmitter, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/fleet/voters", NewVoterHandler(v, nil, logger.Default()).Admit)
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

type fakeRevoker struct {
	ids []string
	n   int
	err error
}

func (f *fakeRevoker) RevokeNode(id string) (int, error) {
	f.ids = append(f.ids, id)
	return f.n, f.err
}

func remove(t *testing.T, v VoterAdmitter, rv CertRevoker) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.DELETE("/fleet/voters/:id", NewVoterHandler(v, rv, logger.Default()).Remove)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/fleet/voters/pi-04", nil))
	return w
}

func TestRemovingANodeAlsoRevokesItsCertificates(t *testing.T) {
	rv := &fakeRevoker{n: 2}
	w := remove(t, &fakeVoters{}, rv)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []string{"pi-04"}, rv.ids)
	assert.Contains(t, w.Body.String(), `"revoked_certificates":2`)
}

func TestTheCertificatesAreRevokedBeforeTheNodeIsRemoved(t *testing.T) {
	// Removing fails (this is a follower), but the node is already locked out.
	rv := &fakeRevoker{n: 1}
	w := remove(t, &fakeVoters{err: replicated.ErrNotLeader{Leader: "10.0.0.3:7947"}}, rv)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, []string{"pi-04"}, rv.ids)
}

func TestARevocationFailureStopsTheRemovalAndIsReported(t *testing.T) {
	f := &fakeVoters{}
	w := remove(t, f, &fakeRevoker{err: assert.AnError})
	assert.GreaterOrEqual(t, w.Code, 500)
	assert.Contains(t, w.Body.String(), "try again")
	assert.False(t, f.removed, "the node is not removed if it could not be locked out first")
}

func removeCall(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.DELETE("/fleet/voters/:id", NewVoterHandler(&fakeVoters{}, nil, logger.Default()).Remove)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/fleet/voters/pi-lost"+query, nil))
	return w
}

func TestRemovingACompromisedNodeSaysWhatElseHasToBeRenewed(t *testing.T) {
	w := removeCall(t, "?compromised=true")
	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "not_clean_until")
	assert.Contains(t, body, "pi fleet secret rotate")
	assert.Contains(t, body, "root of the fleet's certificate authority")
	assert.Contains(t, body, `"available":false`, "what cannot be done yet is said plainly")
	assert.Contains(t, body, "pi ca replace start --stolen")
	assert.Contains(t, body, "409", "a fleet that shares the root is told the command is refused")
	assert.Contains(t, body, "keeps its root to itself")

	assert.NotContains(t, removeCall(t, "").Body.String(), "not_clean_until", "an ordinary removal is unchanged")
}

type fakeMarker struct {
	ids []string
	err error
}

func (f *fakeMarker) MarkCompromised(id string) error { f.ids = append(f.ids, id); return f.err }

func removeWithMarker(t *testing.T, query string, m CompromisedMarker) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewVoterHandler(&fakeVoters{}, nil, logger.Default())
	h.SetCompromisedMarker(m)
	r := gin.New()
	r.DELETE("/fleet/voters/:id", h.Remove)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/fleet/voters/pi-lost"+query, nil))
	return w
}

func TestOnlyARemovalAsCompromisedIsMarkedSoKeyChangesWaitForANewFleetSecret(t *testing.T) {
	m := &fakeMarker{}
	assert.Equal(t, http.StatusOK, removeWithMarker(t, "", m).Code)
	assert.Empty(t, m.ids, "an ordinary removal holds nothing back")
	assert.Equal(t, http.StatusOK, removeWithMarker(t, "?compromised=true", m).Code)
	assert.Equal(t, []string{"pi-lost"}, m.ids)

	failing := &fakeMarker{err: assert.AnError}
	w := removeWithMarker(t, "?compromised=true", failing)
	assert.GreaterOrEqual(t, w.Code, 500, "a mark that was not written is not hidden")
	assert.Contains(t, w.Body.String(), "remove it again with --compromised")
}
