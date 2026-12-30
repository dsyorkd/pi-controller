package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/metricshistory"
)

// operatorOnly are the series the live fleet metrics do not show, so a viewer does not get them.
var operatorOnly = []string{metricshistory.Disk, metricshistory.Temp, metricshistory.Load1}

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
	seconds, ok := historySeconds(c)
	if !ok {
		return
	}
	h.respond(c, h.store.Query(id, seconds, h.now()))
}

// Fleet returns the average CPU and memory over all nodes (with "nodes": how many reported in each point), and disk and
// temperature for operators. ?seconds= works as for a single node.
func (h *MetricsHistoryHandler) Fleet(c *gin.Context) {
	seconds, ok := historySeconds(c)
	if !ok {
		return
	}
	out := h.store.QueryFleet(seconds, h.now())
	delete(out.Series, metricshistory.Load1) // the fleet average covers cpu, memory, disk and temp only
	h.respond(c, out)
}

func (h *MetricsHistoryHandler) respond(c *gin.Context, out metricshistory.History) {
	if role, _ := c.Get(middleware.UserRoleKey); role == "viewer" {
		for _, name := range operatorOnly { // viewers see what the live fleet metrics already show; the rest is for operators
			delete(out.Series, name)
		}
	}
	c.JSON(http.StatusOK, out)
}

// historySeconds reads ?seconds= (default one hour, at most a day) and answers 400 itself when it is bad.
func historySeconds(c *gin.Context) (int, bool) {
	seconds := 3600
	if v := c.Query("seconds"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "seconds must be a positive number"})
			return 0, false
		}
		seconds = min(n, metricshistory.Capacity*60)
	}
	return seconds, true
}
