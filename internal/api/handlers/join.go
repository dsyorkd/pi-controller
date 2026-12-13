package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// JoinHandler issues join tokens and enrolls nodes.
type JoinHandler struct {
	service *services.JoinService
	logger  logger.Interface
}

// NewJoinHandler creates a join handler.
func NewJoinHandler(service *services.JoinService, logger logger.Interface) *JoinHandler {
	return &JoinHandler{service: service, logger: logger.WithField("handler", "join")}
}

// CreateJoinTokenRequest is the body for POST /join-tokens.
type CreateJoinTokenRequest struct {
	Description string `json:"description"`
	// TTL is a Go duration such as "30m". Defaults to 1h, at most 24h.
	TTL string `json:"ttl"`
}

// CreateToken issues a single-use join token (admin only).
func (h *JoinHandler) CreateToken(c *gin.Context) {
	var req CreateJoinTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	var ttl time.Duration
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "ttl must be a duration such as 30m"})
			return
		}
		ttl = d
	}

	plain, jt, err := h.service.CreateToken(req.Description, ttl)
	if err != nil {
		respondServiceError(c, h.logger, err, "Join token", "Failed to create join token")
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"id":         jt.ID,
		"token":      plain,
		"expires_at": jt.ExpiresAt,
	})
}

// JoinRequest is the body for POST /join.
type JoinRequest struct {
	JoinToken    string `json:"join_token" binding:"required"`
	Name         string `json:"name" binding:"required"`
	IPAddress    string `json:"ip_address"`
	MACAddress   string `json:"mac_address" binding:"required"`
	Architecture string `json:"architecture"`
	Model        string `json:"model"`
	SerialNumber string `json:"serial_number"`
	CPUCores     int    `json:"cpu_cores"`
	Memory       int64  `json:"memory"`
}

// Join enrolls a node. It is public: the join token is the credential.
func (h *JoinHandler) Join(c *gin.Context) {
	var req JoinRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	if req.IPAddress == "" {
		req.IPAddress = c.ClientIP()
	}

	res, err := h.service.Join(services.JoinRequest{
		Token: req.JoinToken, Name: req.Name, IPAddress: req.IPAddress, MACAddress: req.MACAddress,
		Architecture: req.Architecture, Model: req.Model, SerialNumber: req.SerialNumber,
		CPUCores: req.CPUCores, Memory: req.Memory,
	})
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to join node")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"node": res.Node, "agent_token": res.AgentToken})
}
