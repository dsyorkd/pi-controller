package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/services"
)

// CreateJoinRequestBody is the body for POST /join-requests. It describes the
// node; no token is needed because an admin approves the request.
type CreateJoinRequestBody struct {
	Name         string `json:"name" binding:"required"`
	IPAddress    string `json:"ip_address"`
	MACAddress   string `json:"mac_address" binding:"required"`
	Architecture string `json:"architecture"`
	Model        string `json:"model"`
	SerialNumber string `json:"serial_number"`
	CPUCores     int    `json:"cpu_cores"`
	Memory       int64  `json:"memory"`
	// AgentCertFingerprint is the SHA-256 of the agent's TLS certificate (optional).
	AgentCertFingerprint string `json:"agent_cert_fingerprint"`
}

// CreateRequest records a node's request to join (public). The reply carries
// the poll token, shown once, and the code the node should display so an admin
// can match the request to the right machine.
func (h *JoinHandler) CreateRequest(c *gin.Context) {
	var req CreateJoinRequestBody
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	if req.IPAddress == "" {
		req.IPAddress = c.ClientIP()
	}
	poll, jr, err := h.service.CreateRequest(services.JoinRequest{
		Name: req.Name, IPAddress: req.IPAddress, MACAddress: req.MACAddress,
		Architecture: req.Architecture, Model: req.Model, SerialNumber: req.SerialNumber,
		CPUCores: req.CPUCores, Memory: req.Memory, AgentCertFingerprint: req.AgentCertFingerprint,
	}, c.ClientIP())
	if err != nil {
		respondServiceError(c, h.logger, err, "Join request", "Failed to create join request")
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"id": jr.ID, "poll_token": poll, "code": jr.Code, "expires_at": jr.ExpiresAt,
	})
}

// PollRequestBody is the body for POST /join-requests/poll. The token goes in
// the body, never the URL, because request URLs are logged.
type PollRequestBody struct {
	PollToken string `json:"poll_token" binding:"required"`
}

// PollRequest reports where a request stands (public; the poll token is the
// credential). Once approved, the first poll returns the node and its agent token.
func (h *JoinHandler) PollRequest(c *gin.Context) {
	var req PollRequestBody
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	poll, err := h.service.Poll(req.PollToken)
	if err != nil {
		respondServiceError(c, h.logger, err, "Join request", "Failed to read join request")
		return
	}
	body := gin.H{"status": poll.Status}
	if poll.Collected {
		body["collected"] = true
	}
	if poll.Result != nil {
		body["node"] = poll.Result.Node
		body["agent_token"] = poll.Result.AgentToken
	}
	c.JSON(http.StatusOK, body)
}

// ListRequests returns requests waiting for a decision (admin).
func (h *JoinHandler) ListRequests(c *gin.Context) {
	reqs, err := h.service.ListRequests()
	if err != nil {
		respondServiceError(c, h.logger, err, "Join request", "Failed to list join requests")
		return
	}
	c.JSON(http.StatusOK, gin.H{"requests": reqs, "total": len(reqs)})
}

func requestID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid join request ID"})
		return 0, false
	}
	return uint(id), true
}

// ApproveRequest enrolls the node behind a request (admin). The agent token
// goes to the node, not to the admin.
func (h *JoinHandler) ApproveRequest(c *gin.Context) {
	id, ok := requestID(c)
	if !ok {
		return
	}
	// The body is optional. {"replace": true} confirms taking over a registered
	// node with the same MAC address; the list shows which one (replaces_node).
	var body struct {
		Replace bool `json:"replace"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
			return
		}
	}
	approval, err := h.service.ApproveRequest(id, body.Replace)
	if err != nil {
		respondServiceError(c, h.logger, err, "Join request", "Failed to approve join request")
		return
	}
	resp := gin.H{"node": approval.Node}
	if approval.PinCleared {
		resp["pin_cleared"] = true
		resp["warning"] = "The old certificate pinned for this node was removed because the new machine did not offer one. Until it joins with its own certificate, the controller cannot verify its agent."
	}
	c.JSON(http.StatusOK, resp)
}

// DenyRequest rejects a request (admin).
func (h *JoinHandler) DenyRequest(c *gin.Context) {
	id, ok := requestID(c)
	if !ok {
		return
	}
	if err := h.service.Deny(id); err != nil {
		respondServiceError(c, h.logger, err, "Join request", "Failed to deny join request")
		return
	}
	c.Status(http.StatusNoContent)
}
