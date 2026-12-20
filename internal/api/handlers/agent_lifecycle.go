package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NodeHeader names the node a request from an agent is about.
const NodeHeader = "X-Pi-Node"

// AgentLifecycleHandler serves what a node says about its own agent's life
// (upgrade mode, uninstall), and the same upgrade mode for admins.
type AgentLifecycleHandler struct {
	service *services.AgentLifecycle
	logger  logger.Interface
}

// NewAgentLifecycleHandler creates the handler.
func NewAgentLifecycleHandler(service *services.AgentLifecycle, log logger.Interface) *AgentLifecycleHandler {
	return &AgentLifecycleHandler{service: service, logger: log.WithField("handler", "agent-lifecycle")}
}

// MaintenanceRequest is the body for starting upgrade mode.
type MaintenanceRequest struct {
	// Duration is a Go duration such as "30m"; it defaults to 15m, at most 24h.
	Duration string `json:"duration"`
}

func (r MaintenanceRequest) parse() (time.Duration, error) {
	if r.Duration == "" {
		return 0, nil
	}
	return time.ParseDuration(r.Duration)
}

// authenticate resolves the calling agent's node from its header and agent
// token. It answers 401 itself when the credentials do not check out.
func (h *AgentLifecycleHandler) authenticate(c *gin.Context) (*models.Node, bool) {
	token := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	node, err := h.service.Authenticate(c.GetHeader(NodeHeader), token)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "invalid node or agent token"})
		return nil, false
	}
	return node, true
}

// AgentStartMaintenance puts the calling node in upgrade mode (agent token).
func (h *AgentLifecycleHandler) AgentStartMaintenance(c *gin.Context) {
	if node, ok := h.authenticate(c); ok {
		h.startMaintenance(c, node.ID)
	}
}

// AgentEndMaintenance ends the calling node's upgrade mode (agent token).
func (h *AgentLifecycleHandler) AgentEndMaintenance(c *gin.Context) {
	if node, ok := h.authenticate(c); ok {
		h.endMaintenance(c, node.ID)
	}
}

// AgentUninstall removes the calling node from its cluster and the fleet
// (agent token). It answers once the node is gone.
func (h *AgentLifecycleHandler) AgentUninstall(c *gin.Context) {
	node, ok := h.authenticate(c)
	if !ok {
		return
	}
	if err := h.service.Uninstall(c.Request.Context(), node.ID); err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to uninstall node")
		return
	}
	h.logger.WithField("node", node.Name).Info("Node uninstalled by its agent")
	c.JSON(http.StatusOK, gin.H{"status": "removed", "node": node.Name})
}

// StartMaintenance puts a node in upgrade mode (operator).
func (h *AgentLifecycleHandler) StartMaintenance(c *gin.Context) {
	if id, ok := nodeID(c); ok {
		h.startMaintenance(c, id)
	}
}

// EndMaintenance ends a node's upgrade mode (operator).
func (h *AgentLifecycleHandler) EndMaintenance(c *gin.Context) {
	if id, ok := nodeID(c); ok {
		h.endMaintenance(c, id)
	}
}

func nodeID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid node ID"})
		return 0, false
	}
	return uint(id), true
}

func (h *AgentLifecycleHandler) startMaintenance(c *gin.Context, id uint) {
	var req MaintenanceRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
			return
		}
	}
	d, err := req.parse()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "duration must look like 30m"})
		return
	}
	until, err := h.service.StartMaintenance(id, d)
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to start upgrade mode")
		return
	}
	c.JSON(http.StatusOK, gin.H{"maintenance_until": until})
}

func (h *AgentLifecycleHandler) endMaintenance(c *gin.Context, id uint) {
	if err := h.service.EndMaintenance(id); err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to end upgrade mode")
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ended"})
}
