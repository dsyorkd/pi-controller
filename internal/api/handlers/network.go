package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NetworkHandler serves the network map.
type NetworkHandler struct {
	service *services.NetworkService
	logger  logger.Interface
}

// NewNetworkHandler creates a network handler. A nil service answers 501.
func NewNetworkHandler(service *services.NetworkService, log logger.Interface) *NetworkHandler {
	return &NetworkHandler{service: service, logger: log.WithField("handler", "network")}
}

// Map returns the discovered network: nodes, subnets and VLANs, inferred
// routers and how they connect.
func (h *NetworkHandler) Map(c *gin.Context) {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Network map needs node agents"})
		return
	}
	m, err := h.service.Map(c.Request.Context())
	if err != nil {
		respondServiceError(c, h.logger, err, "Network map", "Failed to build the network map")
		return
	}
	c.JSON(http.StatusOK, m)
}
