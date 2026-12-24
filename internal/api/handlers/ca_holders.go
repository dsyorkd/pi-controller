package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// CAHolderHandler shows and changes which nodes hold the fleet's root key.
type CAHolderHandler struct {
	svc *services.CAService
	log logger.Interface
}

// NewCAHolderHandler creates the handler.
func NewCAHolderHandler(svc *services.CAService, log logger.Interface) *CAHolderHandler {
	return &CAHolderHandler{svc: svc, log: log}
}

// List answers who holds the root, who could, and what is wrong with that.
func (h *CAHolderHandler) List(c *gin.Context) {
	c.JSON(http.StatusOK, h.svc.HolderReport())
}

type addHolderRequest struct {
	ID string `json:"id" binding:"required"`
	// Fingerprint is the fingerprint of the holder key as that node shows it. It
	// has to match what the fleet has for the node.
	Fingerprint string `json:"fingerprint" binding:"required"`
}

// Add seals the root to a node. It works on a node that holds the root; on any
// other it says which nodes do.
func (h *CAHolderHandler) Add(c *gin.Context) {
	var req addHolderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "id and fingerprint are required"})
		return
	}
	if err := h.svc.AddHolder(middleware.GetUsername(c), req.ID, req.Fingerprint); err != nil {
		respondServiceError(c, h.log, err, "holder", "Could not add the holder")
		return
	}
	c.JSON(http.StatusOK, h.svc.HolderReport())
}

// Remove takes a node's sealed copy away. The last holder cannot be removed.
func (h *CAHolderHandler) Remove(c *gin.Context) {
	if err := h.svc.RemoveHolder(middleware.GetUsername(c), c.Param("id")); err != nil {
		respondServiceError(c, h.log, err, "holder", "Could not remove the holder")
		return
	}
	c.JSON(http.StatusOK, h.svc.HolderReport())
}
