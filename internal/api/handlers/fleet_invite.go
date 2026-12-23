package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NodeIssuer makes the certificate a node needs to join the fleet.
type NodeIssuer interface {
	IssueNode(id, address string) (*services.NodeBundle, error)
}

// InviteHandler lets an admin enrol a node: it returns the CA and a signed
// identity for the node, which the node keeps in its fleet TLS directory.
type InviteHandler struct {
	issuer NodeIssuer
	log    logger.Interface
}

// NewInviteHandler returns the handler.
func NewInviteHandler(i NodeIssuer, log logger.Interface) *InviteHandler {
	return &InviteHandler{issuer: i, log: log}
}

type inviteRequest struct {
	ID      string `json:"id" binding:"required"`
	Address string `json:"address" binding:"required"`
}

// Invite signs an identity for a node. The response holds the node's private
// key, so it is returned once and never stored.
func (h *InviteHandler) Invite(c *gin.Context) {
	var req inviteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "id and address are required"})
		return
	}
	b, err := h.issuer.IssueNode(req.ID, req.Address)
	if err != nil {
		respondServiceError(c, h.log, err, "fleet CA", "Could not issue the node's certificate")
		return
	}
	c.Header("Cache-Control", "no-store")
	// Plain PEM text, so `jq -r` writes usable files (a []byte would be base64).
	c.JSON(http.StatusOK, gin.H{"ca": string(b.CAPEM), "cert": string(b.CertPEM), "key": string(b.KeyPEM), "fingerprint": b.Fingerprint})
}
