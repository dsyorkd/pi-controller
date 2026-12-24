package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

// Bodies are not scanned for words, so a certificate request or a note that
// happens to contain SQL-looking text passes through to field validation.
func TestValidatorDoesNotFilterBodyContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NewValidator(DefaultValidationConfig(), logger.Default()).ValidateRequest())
	r.POST("/api/v1/enrol", func(c *gin.Context) { c.Status(http.StatusOK) })

	body := `{"csr":"-----BEGIN CERTIFICATE REQUEST-----\nMIIB--;DROP\n-----END CERTIFICATE REQUEST-----"}`
	req := httptest.NewRequest("POST", "/api/v1/enrol", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}
