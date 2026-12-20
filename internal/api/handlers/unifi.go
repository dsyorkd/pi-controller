package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// UnifiHandler manages the UniFi connection. The API key goes in and never
// comes back out.
type UnifiHandler struct {
	service *services.UnifiService
	logger  logger.Interface
}

// NewUnifiHandler creates the handler. A nil service answers 501.
func NewUnifiHandler(service *services.UnifiService, log logger.Interface) *UnifiHandler {
	return &UnifiHandler{service: service, logger: log.WithField("handler", "unifi")}
}

func (h *UnifiHandler) ready(c *gin.Context) bool {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "UniFi integration is unavailable"})
		return false
	}
	return true
}

// Status returns the saved address and whether a key is stored.
func (h *UnifiHandler) Status(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.service.Status()
	if err != nil {
		respondServiceError(c, h.logger, err, "UniFi settings", "Failed to read UniFi settings")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Save stores the console address and, when given, a new API key.
func (h *UnifiHandler) Save(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var in services.UnifiSettings
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Validation Failed", "message": "Send the console address and API key as JSON"})
		return
	}
	st, err := h.service.Save(in)
	if err != nil {
		respondServiceError(c, h.logger, err, "UniFi settings", "Failed to save UniFi settings")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Forget removes the saved address and key.
func (h *UnifiHandler) Forget(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.service.Forget(); err != nil {
		respondServiceError(c, h.logger, err, "UniFi settings", "Failed to remove UniFi settings")
		return
	}
	c.Status(http.StatusNoContent)
}

// Test reads the console once, bypassing the cache, and reports what it found.
func (h *UnifiHandler) Test(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	inv, err := h.service.Inventory(c.Request.Context(), true)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"ok": true, "site": inv.Site, "devices": len(inv.Devices), "networks": len(inv.Networks)})
	case errors.Is(err, services.ErrUnifiRejected):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "message": "UniFi rejected the API key. Create a new one in UniFi under Settings > Control Plane > Integrations."})
	case errors.Is(err, services.ErrUnifiUnreachable):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "message": "Could not reach the console. Check the address, and tick the self-signed option if it uses its own certificate."})
	default:
		respondServiceError(c, h.logger, err, "UniFi", "UniFi test failed")
	}
}
