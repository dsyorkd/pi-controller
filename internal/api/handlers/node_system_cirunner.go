package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// CIRunner shows whether build jobs are on for a node. Admin only.
func (h *NodeSystemHandler) CIRunner(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.CIRunner(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read build jobs") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// EnableCIRunner turns build jobs on. Admin only; audited, without the token.
func (h *NodeSystemHandler) EnableCIRunner(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req services.CIRunnerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send the Git server address and its registration token"})
		return
	}
	out, err := h.service.EnableCIRunner(c.Request.Context(), id, req, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to turn build jobs on") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// DisableCIRunner turns build jobs off. Admin only; audited.
func (h *NodeSystemHandler) DisableCIRunner(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.DisableCIRunner(c.Request.Context(), id, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to turn build jobs off") {
		return
	}
	c.JSON(http.StatusOK, out)
}
