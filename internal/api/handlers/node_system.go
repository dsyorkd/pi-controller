package handlers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

const notImplemented = "Not Implemented"

// unavailable answers 501 and reports true when the controller has no agent
// client, which the system routes need.
func (h *NodeSystemHandler) unavailable(c *gin.Context) bool {
	if h.service != nil {
		return false
	}
	c.JSON(http.StatusNotImplemented, gin.H{"error": notImplemented, "message": "Node system view needs node agents"})
	return true
}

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
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	inv, err := h.service.Inventory(c.Request.Context(), id)
	if h.fail(c, err, "Failed to read the node's system inventory") {
		return
	}
	c.JSON(http.StatusOK, inv)
}

// fail answers an error and reports whether there was one.
func (h *NodeSystemHandler) fail(c *gin.Context, err error, message string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, services.ErrAgentTooOld) {
		c.JSON(http.StatusNotImplemented, gin.H{"error": notImplemented, "message": "This node's agent is too old for this view. Update the agent on the node."})
		return true
	}
	respondServiceError(c, h.logger, err, "Node or service", message)
	return true
}

// ServiceAction starts, stops, restarts, enables or disables a service. Admin
// only; every attempt is audited.
func (h *NodeSystemHandler) ServiceAction(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	svc, err := h.service.ServiceAction(c.Request.Context(), id, c.Param("unit"), c.Param("action"), middleware.GetUsername(c))
	if h.fail(c, err, "Failed to change the service") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"service": svc})
}

// ServiceLogs returns the newest journal lines of a service.
func (h *NodeSystemHandler) ServiceLogs(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	lines, err := strconv.Atoi(c.DefaultQuery("lines", "200"))
	if err != nil || lines < 1 || lines > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Validation Failed", "message": "lines must be a number from 1 to 1000"})
		return
	}
	out, err := h.service.ServiceLogs(c.Request.Context(), id, c.Param("unit"), lines)
	if h.fail(c, err, "Failed to read the service's log") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"lines": out})
}

// Actions lists what has been changed on the node, newest first.
func (h *NodeSystemHandler) Actions(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.Actions(id, 100)
	if h.fail(c, err, "Failed to list the node's actions") {
		return
	}
	c.JSON(http.StatusOK, gin.H{"actions": out})
}
