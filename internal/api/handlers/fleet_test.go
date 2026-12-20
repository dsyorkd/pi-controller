package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/dsyorkd/pi-controller/internal/fleet"
)

type fakeMembers []fleet.Member

func (f fakeMembers) Members() []fleet.Member { return f }

func get(h *FleetHandler) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/fleet/members", h.Members)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fleet/members", nil))
	return w
}

func TestFleetMembersOff(t *testing.T) {
	w := get(NewFleetHandler(nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"enabled":false,"members":[]}`, w.Body.String())
}

func TestFleetMembersOn(t *testing.T) {
	w := get(NewFleetHandler(fakeMembers{{Name: "pi-03", Address: "10.0.0.3", Port: 7946, Online: true, Self: true, Meta: fleet.Meta{Serves: true, APIPort: 8080}}}))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"enabled":true`)
	assert.Contains(t, w.Body.String(), `"name":"pi-03"`)
	assert.Contains(t, w.Body.String(), `"serves":true`)
}
