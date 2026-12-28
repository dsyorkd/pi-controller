package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

func TestClusterErrorsKeepTheirStatusAndWording(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"missing", services.ErrNotFound, http.StatusNotFound, "Cluster not found"},
		{"duplicate name", services.ErrAlreadyExists, http.StatusConflict, "Cluster with that name already exists"},
		{"still has nodes", services.ErrHasAssociatedResources, http.StatusConflict, "Cannot delete cluster with associated nodes"},
		{"bad input", fmt.Errorf("name is empty: %w", services.ErrInvalidInput), http.StatusBadRequest, ""},
		{"anything else", errors.New("disk on fire"), http.StatusInternalServerError, "Failed to get cluster"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			NewClusterHandler(nil, logger.Default()).handleServiceError(c, tc.err, "Failed to get cluster")
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.status, w.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if tc.message != "" && body["message"] != tc.message {
				t.Fatalf("message = %q, want %q", body["message"], tc.message)
			}
		})
	}
}
