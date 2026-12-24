package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NodeHandler handles node-related API operations
type NodeHandler struct {
	service *services.NodeService
	logger  logger.Interface
}

// NewNodeHandler creates a new node handler
func NewNodeHandler(service *services.NodeService, logger logger.Interface) *NodeHandler {
	return &NodeHandler{
		service: service,
		logger:  logger.WithField("handler", "node"),
	}
}

func (h *NodeHandler) fail(c *gin.Context, err error, message string) {
	respondServiceError(c, h.logger, err, "Node", message)
}

// List returns all nodes
func (h *NodeHandler) List(c *gin.Context) {
	limit, offset := parsePaging(c)
	opts := services.NodeListOptions{
		IncludeGPIO: c.Query("include_gpio") == "true",
		Limit:       limit,
		Offset:      offset,
	}

	clusterID, ok := queryUint(c, "cluster_id")
	if !ok {
		return
	}
	opts.ClusterID = clusterID
	if s := c.Query("status"); s != "" {
		status := models.NodeStatus(s)
		opts.Status = &status
	}
	if r := c.Query("role"); r != "" {
		role := models.NodeRole(r)
		opts.Role = &role
	}

	nodes, total, err := h.service.List(opts)
	if err != nil {
		h.fail(c, err, "Failed to list nodes")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"nodes":  nodes,
		"count":  len(nodes),
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// Create creates a new node
func (h *NodeHandler) Create(c *gin.Context) {
	var req services.CreateNodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	node, err := h.service.Create(req)
	if err != nil {
		h.fail(c, err, "Failed to create node")
		return
	}

	h.logger.WithField("node_id", node.ID).Info("Created new node")
	c.JSON(http.StatusCreated, node)
}

// Get returns a specific node by ID
func (h *NodeHandler) Get(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	node, err := h.service.GetByID(id, c.Query("include_gpio") == "true")
	if err != nil {
		h.fail(c, err, "Failed to get node")
		return
	}
	c.JSON(http.StatusOK, node)
}

// Update updates a node
func (h *NodeHandler) Update(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	var req services.UpdateNodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	// Where a node is, what it is, and which cluster it belongs to decide where the
	// controller sends its agent token and K3s commands, so only an admin changes them.
	if role := middleware.GetUserRole(c); role != "" && role != middleware.RoleAdmin {
		current, err := h.service.GetByID(id, false)
		if err != nil {
			h.fail(c, err, "Failed to update node")
			return
		}
		if req.ChangesIdentity(current) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden", "message": "Changing a node's address, MAC address, status, role or cluster needs the admin role"})
			return
		}
		// Unchanged is fine, but the write must not carry those fields at all.
		req = req.WithoutIdentity(current)
	}

	node, err := h.service.Update(id, req)
	if err != nil {
		h.fail(c, err, "Failed to update node")
		return
	}

	h.logger.WithField("node_id", node.ID).Info("Updated node")
	c.JSON(http.StatusOK, node)
}

// Delete deletes a node
func (h *NodeHandler) Delete(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	if err := h.service.Delete(id); err != nil {
		h.fail(c, err, "Failed to delete node")
		return
	}

	h.logger.WithField("node_id", id).Info("Deleted node")
	c.Status(http.StatusNoContent)
}

// ListGPIO returns all GPIO devices for a node
func (h *NodeHandler) ListGPIO(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	devices, err := h.service.GetGPIODevices(id)
	if err != nil {
		h.fail(c, err, "Failed to list node GPIO devices")
		return
	}

	c.JSON(http.StatusOK, gin.H{"devices": devices, "count": len(devices), "total": len(devices), "node_id": id})
}

// ProvisionRequest is the body for provisioning a node into a cluster
type ProvisionRequest struct {
	ClusterID uint `json:"cluster_id" binding:"required"`
	// Role is "worker" (the default) or "master" to join as another control
	// plane server of a multi-server cluster.
	Role string `json:"role"`
}

// Provision provisions a node to a cluster
func (h *NodeHandler) Provision(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	var req ProvisionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	role := models.NodeRole(req.Role)
	if req.Role == "" {
		role = models.NodeRoleWorker
	}
	if err := h.service.ProvisionAs(id, req.ClusterID, role); err != nil {
		h.fail(c, err, "Failed to provision node")
		return
	}

	h.logger.WithFields(map[string]interface{}{"node_id": id, "cluster_id": req.ClusterID}).Info("Provisioned node")
	c.JSON(http.StatusOK, gin.H{"message": "Node provisioned", "node_id": id, "cluster_id": req.ClusterID})
}

// Deprovision removes a node from its cluster
func (h *NodeHandler) Deprovision(c *gin.Context) {
	id, ok := parseID(c, "node")
	if !ok {
		return
	}

	if c.Query("server") == "remove" {
		res, err := h.service.RemoveServer(c.Request.Context(), id, services.RemoveServerOptions{
			Actor: middleware.GetUsername(c), Confirm: c.Query("confirm"), Force: c.Query("force") == "true"})
		if err != nil {
			h.fail(c, err, "Failed to remove server")
			return
		}
		h.logger.WithField("node_id", id).Info("Removed server from its cluster")
		c.JSON(http.StatusOK, gin.H{"message": "Server removed", "node_id": id, "warnings": res.Warnings})
		return
	}
	if err := h.service.Deprovision(id); err != nil {
		h.fail(c, err, "Failed to deprovision node")
		return
	}

	h.logger.WithField("node_id", id).Info("Deprovisioned node")
	c.JSON(http.StatusOK, gin.H{"message": "Node deprovisioned", "node_id": id})
}
