package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NodeSystemHandler serves a node's operating system inventory.
type NodeSystemHandler struct {
	service *services.NodeSystemService
	logger  logger.Interface
}

// NewNodeSystemHandler creates the handler. A nil service answers 501.
func NewNodeSystemHandler(service *services.NodeSystemService, log logger.Interface) *NodeSystemHandler {
	return &NodeSystemHandler{service: service, logger: log.WithField("handler", "node_system")}
}

// Get returns the node's disks, mounts, services, pending updates, time sync
// and DNS, read live from its agent.
func (h *NodeSystemHandler) Get(c *gin.Context) {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Node system view needs node agents"})
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	inv, err := h.service.Inventory(c.Request.Context(), id)
	if errors.Is(err, services.ErrAgentTooOld) {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "This node's agent is too old for this view. Update the agent on the node."})
		return
	}
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to read the node's system inventory")
		return
	}
	c.JSON(http.StatusOK, inv)
}
