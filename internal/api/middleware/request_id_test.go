package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestRequestIDKeepsOnlyPlainClientValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestID())
	r.GET("/", func(c *gin.Context) { c.String(http.StatusOK, GetRequestID(c)) })

	send := func(id string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if id != "" {
			req.Header.Set(RequestIDHeader, id)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, w.Body.String(), w.Header().Get(RequestIDHeader))
		return w.Body.String()
	}

	assert.Equal(t, "abc-123", send("abc-123"))
	for _, bad := range []string{strings.Repeat("a", 65), "has space", "semi;colon", "tab\there"} {
		got := send(bad)
		assert.NotEqual(t, bad, got)
		assert.Len(t, got, 16)
	}
	assert.Len(t, send(""), 16)
}
