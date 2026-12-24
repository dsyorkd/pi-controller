package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A path id that is not a number is refused with 400 and the same message for
// every handler that reads one, before any service is touched.
func TestBadPathIDsAreRefusedBeforeAnyServiceIsUsed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/clusters/:id", (&ClusterHandler{}).Get)
	r.DELETE("/clusters/:id", (&ClusterHandler{}).Delete)
	r.GET("/clusters/:id/nodes", (&ClusterHandler{}).ListNodes)
	r.POST("/nodes/:id/maintenance", (&AgentLifecycleHandler{}).StartMaintenance)
	r.POST("/join-requests/:id/approve", (&JoinHandler{}).ApproveRequest)

	for _, tc := range []struct{ method, path, message string }{
		{http.MethodGet, "/clusters/abc", "Invalid cluster ID"},
		{http.MethodDelete, "/clusters/-1", "Invalid cluster ID"},
		{http.MethodGet, "/clusters/99999999999/nodes", "Invalid cluster ID"},
		{http.MethodPost, "/nodes/abc/maintenance", "Invalid node ID"},
		{http.MethodPost, "/join-requests/x/approve", "Invalid join request ID"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusBadRequest, w.Code, tc.path)
		assert.Contains(t, w.Body.String(), tc.message, tc.path)
		assert.Contains(t, w.Body.String(), "Bad Request", tc.path)
	}
}
