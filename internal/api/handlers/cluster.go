package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// ClusterHandler handles cluster-related API operations
type ClusterHandler struct {
	service *services.ClusterService
	k3s     *services.K3sService
	monitor *services.ClusterMonitor
	logger  logger.Interface
}

// SetMonitor enables the live Kubernetes endpoint.
func (h *ClusterHandler) SetMonitor(m *services.ClusterMonitor) { h.monitor = m }

// Kubernetes returns the cluster's live state (nodes, pods, version) read
// from its Kubernetes API rather than from the database.
func (h *ClusterHandler) Kubernetes(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid cluster ID"})
		return
	}
	if h.monitor == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "K3s management is not enabled on this controller"})
		return
	}
	info, err := h.monitor.Live(c.Request.Context(), uint(id))
	if err != nil {
		respondServiceError(c, h.logger, err, "Cluster", "Failed to read Kubernetes state")
		return
	}
	c.JSON(http.StatusOK, info)
}

// SetK3s enables the bootstrap endpoint.
func (h *ClusterHandler) SetK3s(k *services.K3sService) { h.k3s = k }

// BootstrapRequest is the body for bootstrapping a cluster on a node.
type BootstrapRequest struct {
	// NodeID is the node to install the first server on. Optional when the
	// cluster was defined with a control plane node.
	NodeID  uint   `json:"node_id"`
	Version string `json:"version"`
	// HA starts a multi-server cluster (embedded etcd) so more servers can join.
	HA bool `json:"ha"`
}

// Bootstrap installs a K3s server on the chosen node. It answers 202 with the
// cluster, which turns active (or failed) once the install finishes.
func (h *ClusterHandler) Bootstrap(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid cluster ID"})
		return
	}
	if h.k3s == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "K3s management is not enabled on this controller"})
		return
	}
	var req BootstrapRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	cluster, err := h.k3s.Bootstrap(uint(id), req.NodeID, req.Version, req.HA)
	if err != nil {
		respondServiceError(c, h.logger, err, "Cluster or node", "Failed to bootstrap cluster")
		return
	}
	h.logger.WithFields(map[string]interface{}{"cluster_id": id, "node_id": req.NodeID}).Info("Cluster bootstrap started")
	c.JSON(http.StatusAccepted, cluster)
}

// NewClusterHandler creates a new cluster handler
func NewClusterHandler(service *services.ClusterService, logger logger.Interface) *ClusterHandler {
	return &ClusterHandler{
		service: service,
		logger:  logger.WithField("handler", "cluster"),
	}
}

// Request and response types are now defined in the services package

// List returns all clusters
func (h *ClusterHandler) List(c *gin.Context) {
	// Parse query parameters
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))

	opts := services.ClusterListOptions{
		Limit:  limit,
		Offset: offset,
	}

	clusters, total, err := h.service.List(opts)
	if err != nil {
		h.handleServiceError(c, err, "Failed to list clusters")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"clusters": clusters,
		"count":    len(clusters),
		"total":    total,
		"limit":    limit,
		"offset":   offset,
	})
}

// Create creates a new cluster
func (h *ClusterHandler) Create(c *gin.Context) {
	var req services.CreateClusterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": err.Error(),
		})
		return
	}

	cluster, err := h.service.Create(req)
	if err != nil {
		h.handleServiceError(c, err, "Failed to create cluster")
		return
	}

	h.logger.WithField("cluster_id", cluster.ID).Info("Created new cluster")
	if req.Start {
		h.startCreated(c, cluster, req)
		return
	}
	c.JSON(http.StatusCreated, cluster)
}

// startCreated installs K3s on the new cluster's first control plane node. The
// cluster exists either way, so a failure to start still answers 201 with the
// cluster, its status_message saying why; start it again with the bootstrap
// endpoint.
func (h *ClusterHandler) startCreated(c *gin.Context, cluster *models.Cluster, req services.CreateClusterRequest) {
	if h.k3s == nil {
		cluster.StatusMessage = "K3s management is not enabled on this controller"
		c.JSON(http.StatusCreated, cluster)
		return
	}
	started, err := h.k3s.Bootstrap(cluster.ID, 0, req.Version, req.HA)
	if err != nil {
		h.logger.WithError(err).WithField("cluster_id", cluster.ID).Warn("Cluster created but could not start")
		cluster.StatusMessage = "Created, but not started: " + err.Error()
		c.JSON(http.StatusCreated, cluster)
		return
	}
	c.JSON(http.StatusCreated, started)
}

// Get returns a specific cluster by ID
func (h *ClusterHandler) Get(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid cluster ID",
		})
		return
	}

	cluster, err := h.service.GetByID(uint(id))
	if err != nil {
		h.handleServiceError(c, err, "Failed to get cluster")
		return
	}

	c.JSON(http.StatusOK, cluster)
}

// Update updates a cluster
func (h *ClusterHandler) Update(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid cluster ID",
		})
		return
	}

	var req services.UpdateClusterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": err.Error(),
		})
		return
	}

	cluster, err := h.service.Update(uint(id), req)
	if err != nil {
		h.handleServiceError(c, err, "Failed to update cluster")
		return
	}

	h.logger.WithField("cluster_id", cluster.ID).Info("Updated cluster")
	c.JSON(http.StatusOK, cluster)
}

// Delete deletes a cluster
func (h *ClusterHandler) Delete(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid cluster ID",
		})
		return
	}

	if err := h.service.Delete(uint(id)); err != nil {
		h.handleServiceError(c, err, "Failed to delete cluster")
		return
	}

	h.logger.WithField("cluster_id", id).Info("Deleted cluster")
	c.JSON(http.StatusNoContent, nil)
}

// ListNodes returns all nodes for a specific cluster
func (h *ClusterHandler) ListNodes(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid cluster ID",
		})
		return
	}

	nodes, err := h.service.GetNodes(uint(id))
	if err != nil {
		h.handleServiceError(c, err, "Failed to list cluster nodes")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"nodes":      nodes,
		"count":      len(nodes),
		"cluster_id": uint(id),
	})
}

// Status returns the status of a cluster
func (h *ClusterHandler) Status(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Bad Request",
			"message": "Invalid cluster ID",
		})
		return
	}

	status, err := h.service.GetStatus(uint(id))
	if err != nil {
		h.handleServiceError(c, err, "Failed to get cluster status")
		return
	}

	c.JSON(http.StatusOK, status)
}

// handleServiceError handles service layer errors and maps them to appropriate HTTP responses
func (h *ClusterHandler) handleServiceError(c *gin.Context, err error, message string) {
	h.logger.WithError(err).Error(message)

	if services.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Not Found",
			"message": "Cluster not found",
		})
		return
	}

	if services.IsAlreadyExists(err) {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "Conflict",
			"message": "Cluster with that name already exists",
		})
		return
	}

	if err == services.ErrHasAssociatedResources {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "Conflict",
			"message": "Cannot delete cluster with associated nodes",
		})
		return
	}

	if services.IsValidationFailed(err) || services.IsInvalidInput(err) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Validation Failed",
			"message": err.Error(),
		})
		return
	}

	// Default to internal server error
	c.JSON(http.StatusInternalServerError, gin.H{
		"error":   "Internal Server Error",
		"message": message,
	})
}
