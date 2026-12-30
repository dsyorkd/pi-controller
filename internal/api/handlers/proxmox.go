package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// ProxmoxHandler manages the Proxmox connection. The token secret goes in and
// never comes back out.
type ProxmoxHandler struct {
	service *services.ProxmoxService
	logger  logger.Interface
}

// NewProxmoxHandler creates the handler. A nil service answers 501.
func NewProxmoxHandler(service *services.ProxmoxService, log logger.Interface) *ProxmoxHandler {
	return &ProxmoxHandler{service: service, logger: log.WithField("handler", "proxmox")}
}

func (h *ProxmoxHandler) ready(c *gin.Context) bool {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Proxmox integration is unavailable"})
		return false
	}
	return true
}

// Status returns the saved address and token ID, and whether a secret is stored.
func (h *ProxmoxHandler) Status(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.service.Status()
	if err != nil {
		respondServiceError(c, h.logger, err, "Proxmox settings", "Failed to read Proxmox settings")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Save stores the connection and, when given, a new token secret and the
// fingerprint of the certificate to trust.
func (h *ProxmoxHandler) Save(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var in services.ProxmoxSettings
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Validation Failed", "message": "Send the address, token ID and token secret as JSON"})
		return
	}
	st, err := h.service.Save(in)
	if err != nil {
		respondServiceError(c, h.logger, err, "Proxmox settings", "Failed to save Proxmox settings")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Forget removes the saved connection.
func (h *ProxmoxHandler) Forget(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.service.Forget(); err != nil {
		respondServiceError(c, h.logger, err, "Proxmox settings", "Failed to remove Proxmox settings")
		return
	}
	c.Status(http.StatusNoContent)
}

// Certificate shows the certificate a server presents so its fingerprint can be
// compared with the one Proxmox shows. Only a handshake is made.
func (h *ProxmoxHandler) Certificate(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Validation Failed", "message": "Send the address as JSON"})
		return
	}
	info, err := h.service.CheckCertificate(c.Request.Context(), in.URL)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, info)
	case errors.Is(err, services.ErrProxmoxUnreachable):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "message": "Could not reach the server. Check the address and that port 8006 is open."})
	default:
		respondServiceError(c, h.logger, err, "Proxmox certificate", "Failed to check the certificate")
	}
}

// Test reads the server once, bypassing the reuse, and reports what it found.
func (h *ProxmoxHandler) Test(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	inv, err := h.service.Inventory(c.Request.Context(), true)
	var cert *services.ProxmoxCertError
	switch {
	case err == nil && len(inv.Hosts) == 0:
		c.JSON(http.StatusOK, gin.H{"ok": true, "hosts": 0, "summary": inv.Describe(),
			"message": "The token connected but sees nothing. Give the token the PVEAuditor role on path / (a token with privilege separation needs its own permission)."})
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"ok": true, "hosts": len(inv.Hosts), "summary": inv.Describe(), "partial": inv.Truncated})
	case errors.As(err, &cert):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "certificate": true, "changed": cert.Changed, "fingerprint": cert.Fingerprint, "message": cert.Error()})
	case errors.Is(err, services.ErrProxmoxRejected):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "message": "Proxmox rejected the API token. Check the token ID and secret."})
	case errors.Is(err, services.ErrProxmoxUnreachable):
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "message": "Could not reach the server. Check the address and that port 8006 is open."})
	default:
		respondServiceError(c, h.logger, err, "Proxmox", "Proxmox test failed")
	}
}
