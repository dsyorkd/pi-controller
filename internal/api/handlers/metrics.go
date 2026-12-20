package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// MetricsHandler serves live fleet metrics and where they come from.
type MetricsHandler struct {
	service *services.MetricsService
	logger  logger.Interface
}

// NewMetricsHandler creates a metrics handler.
func NewMetricsHandler(service *services.MetricsService, log logger.Interface) *MetricsHandler {
	return &MetricsHandler{service: service, logger: log.WithField("handler", "metrics")}
}

// Sources returns where metrics are read from.
func (h *MetricsHandler) Sources(c *gin.Context) {
	src, err := h.service.Sources()
	if err != nil {
		respondServiceError(c, h.logger, err, "Metrics source", "Failed to read metric sources")
		return
	}
	c.JSON(http.StatusOK, src)
}

// SetSources saves where metrics are read from. An empty address forgets it.
func (h *MetricsHandler) SetSources(c *gin.Context) {
	var req services.MetricsSources
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid request body"})
		return
	}
	src, err := h.service.SetSources(req)
	if err != nil {
		respondServiceError(c, h.logger, err, "Metrics source", "Failed to save metric sources")
		return
	}
	c.JSON(http.StatusOK, src)
}

// Fleet returns CPU, memory and network series for each machine.
// The optional "seconds" parameter sets how far back to look.
func (h *MetricsHandler) Fleet(c *gin.Context) {
	secs, _ := strconv.Atoi(c.Query("seconds"))
	data, err := h.service.Fleet(c.Request.Context(), secs)
	if err != nil {
		respondServiceError(c, h.logger, err, "Metrics", "Failed to read metrics")
		return
	}
	c.JSON(http.StatusOK, data)
}
