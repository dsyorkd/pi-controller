package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/metricshistory"
)

// MetricsHistoryHandler serves the history the controller keeps in memory.
type MetricsHistoryHandler struct {
	store *metricshistory.Store
	now   func() time.Time
}

// NewMetricsHistoryHandler creates the handler.
func NewMetricsHistoryHandler(store *metricshistory.Store) *MetricsHistoryHandler {
	return &MetricsHistoryHandler{store: store, now: time.Now}
}

// Node returns one node's recent history. ?seconds= picks how far back (default one hour, at most a day).
func (h *MetricsHistoryHandler) Node(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	seconds := 3600
	if v := c.Query("seconds"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "seconds must be a positive number"})
			return
		}
		seconds = min(n, metricshistory.Capacity*60)
	}
	c.JSON(http.StatusOK, h.store.Query(id, seconds, h.now()))
}
