package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// UpdatePlanHandler answers what a cluster update would do, without doing it.
type UpdatePlanHandler struct {
	svc *services.UpdatePlanner
	log logger.Interface
}

// NewUpdatePlanHandler creates the handler. A nil planner answers 501.
func NewUpdatePlanHandler(svc *services.UpdatePlanner, log logger.Interface) *UpdatePlanHandler {
	return &UpdatePlanHandler{svc: svc, log: log}
}

// Plan reads the cluster's nodes and returns the plan and the facts it was built from.
func (h *UpdatePlanHandler) Plan(c *gin.Context) {
	if h.svc == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Cluster updates are not available on this controller"})
		return
	}
	var req services.UpdatePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "the request must be JSON with a cluster name"})
		return
	}
	view, err := h.svc.Plan(c.Request.Context(), req)
	if err != nil {
		respondServiceError(c, h.log, err, "cluster", "Could not build the update plan")
		return
	}
	c.JSON(http.StatusOK, view)
}
