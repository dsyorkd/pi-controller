package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// EnrolHandler enrols nodes into the fleet's encrypted traffic.
type EnrolHandler struct {
	svc *services.FleetEnrolService
	log logger.Interface
}

// NewEnrolHandler returns the handler.
func NewEnrolHandler(svc *services.FleetEnrolService, log logger.Interface) *EnrolHandler {
	return &EnrolHandler{svc: svc, log: log}
}

type enrolTokenRequest struct {
	ID      string `json:"id" binding:"required"`
	Address string `json:"address" binding:"required"`
	// Minutes is how long the token lives (default 60, at most 1440).
	Minutes int `json:"minutes"`
	// Replace asks for a new identity for a node id that already has a
	// certificate (the node is lost or being set up again). Enrolling with the
	// token revokes the old certificates.
	Replace bool `json:"replace"`
}

// CreateToken is for admins: it makes a single-use token for one node.
func (h *EnrolHandler) CreateToken(c *gin.Context) {
	var req enrolTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "id and address are required"})
		return
	}
	t, err := h.svc.CreateToken(req.ID, req.Address, time.Duration(req.Minutes)*time.Minute, middleware.GetUsername(c), req.Replace)
	if err != nil {
		respondServiceError(c, h.log, err, "fleet CA", "Could not create the enrolment token")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, t)
}

type enrolRequest struct {
	TokenID string `json:"token_id" binding:"required"`
	CSR     string `json:"csr" binding:"required"`
	MAC     string `json:"mac" binding:"required"`
}

// Enrol is public: the MAC over the CSR is the credential. It answers with the
// CA and the node's signed certificate.
func (h *EnrolHandler) Enrol(c *gin.Context) {
	var req enrolRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "token_id, csr and mac are required"})
		return
	}
	caPEM, certPEM, err := h.svc.Redeem(req.TokenID, []byte(req.CSR), req.MAC)
	if err != nil {
		respondServiceError(c, h.log, err, "enrolment token", "Could not enrol the node")
		return
	}
	c.JSON(http.StatusOK, gin.H{"ca": string(caPEM), "cert": string(certPEM)})
}
