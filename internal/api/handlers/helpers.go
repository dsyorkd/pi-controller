package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// parseID parses the ":id" path parameter. On failure it writes a 400 response
// and returns false.
func parseID(c *gin.Context, resource string) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid " + resource + " ID",
		})
		return 0, false
	}
	return uint(id), true
}

// parsePaging reads limit/offset query parameters with sane defaults.
func parsePaging(c *gin.Context) (limit, offset int) {
	limit, _ = strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ = strconv.Atoi(c.DefaultQuery("offset", "0"))
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// queryUint parses an optional unsigned integer query parameter.
func queryUint(c *gin.Context, name string) (*uint, bool) {
	raw := c.Query(name)
	if raw == "" {
		return nil, true
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid " + name + " parameter",
		})
		return nil, false
	}
	u := uint(v)
	return &u, true
}

// queryTime parses an optional RFC3339 time query parameter.
func queryTime(c *gin.Context, name string) (*time.Time, bool) {
	raw := c.Query(name)
	if raw == "" {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid " + name + " parameter, expected RFC3339",
		})
		return nil, false
	}
	return &t, true
}

const badGatewayError = "Bad Gateway"

// respondServiceError maps service-layer errors to HTTP responses.
// respondBusy answers a request the database could not take in time: 503 with a
// retry hint, not a 500 that looks like a bug.
func respondBusy(c *gin.Context) {
	c.Header("Retry-After", "5")
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Service Unavailable", "code": "database_busy", "message": storage.BusyMessage})
}

func respondServiceError(c *gin.Context, log logger.Interface, err error, resource, message string) {
	log.WithError(err).Error(message)

	if notLeaderResponse(c, err) {
		return
	}
	switch {
	case storage.IsBusy(err):
		respondBusy(c)
	case services.IsNotFound(err):
		c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": resource + " not found"})
	case services.IsAlreadyExists(err):
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": resource + " already exists"})
	case errors.Is(err, services.ErrUnauthorized):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "invalid or expired credentials"})
	case services.IsAgentUnavailable(err):
		c.JSON(http.StatusBadGateway, gin.H{"error": badGatewayError, "message": "Node agent unavailable: " + err.Error()})
	case errors.Is(err, services.ErrClusterUnreachable):
		c.JSON(http.StatusBadGateway, gin.H{"error": badGatewayError, "message": "Kubernetes API unreachable: " + err.Error()})
	case errors.Is(err, services.ErrMetricsUnavailable):
		c.JSON(http.StatusBadGateway, gin.H{"error": badGatewayError, "message": "The metrics source could not be reached. Check its address under Observe."})
	case errors.Is(err, services.ErrNotHolder):
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": err.Error()})
	case errors.Is(err, services.ErrExistingData):
		// A code the UI can act on: this conflict is answered by choosing reuse or start fresh, not by trying again.
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "code": "existing_data", "message": err.Error()})
	case services.IsConflict(err) || err == services.ErrHasAssociatedResources:
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": err.Error()})
	case services.IsValidationFailed(err) || services.IsInvalidInput(err):
		c.JSON(http.StatusBadRequest, gin.H{"error": "Validation Failed", "message": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": message})
	}
}
