package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// ClusterCAHandler gives a cluster certificates from the fleet CA.
type ClusterCAHandler struct {
	svc      *services.ClusterCAService
	clusters *services.ClusterService
	logger   logger.Interface
}

// NewClusterCAHandler creates the handler. A nil service answers 501.
func NewClusterCAHandler(svc *services.ClusterCAService, clusters *services.ClusterService, log logger.Interface) *ClusterCAHandler {
	return &ClusterCAHandler{svc: svc, clusters: clusters, logger: log.WithField("handler", "cluster-ca")}
}

func (h *ClusterCAHandler) id(c *gin.Context) (uint, bool) {
	if h.svc == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Cluster certificates are unavailable on this controller"})
		return 0, false
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		badRequest(c, "Invalid cluster ID")
		return 0, false
	}
	return uint(id), true
}

// Status reports whether the cluster can get certificates from the fleet CA,
// and finishes setting up the issuer once cert-manager is running (admin).
func (h *ClusterCAHandler) Status(c *gin.Context) {
	id, ok := h.id(c)
	if !ok {
		return
	}
	st, err := h.svc.Status(c.Request.Context(), id)
	if err != nil {
		respondServiceError(c, h.logger, err, "Cluster", "Failed to read the cluster's certificate setup")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Enable issues the cluster its own intermediate CA and installs cert-manager
// (admin). The root key never leaves the controller. The body may name the
// domains the cluster's certificates are for: {"domains": ["apps.lab.home.arpa"]}.
func (h *ClusterCAHandler) Enable(c *gin.Context) {
	id, ok := h.id(c)
	if !ok {
		return
	}
	var body struct {
		Domains []string `json:"domains"`
	}
	if !bindOptionalJSON(c, &body) {
		return
	}
	cl, err := h.clusters.GetByID(id)
	if err != nil {
		respondServiceError(c, h.logger, err, "Cluster", "Failed to read the cluster")
		return
	}
	st, err := h.svc.Enable(c.Request.Context(), id, cl.Name, body.Domains)
	if err != nil {
		respondServiceError(c, h.logger, err, "Cluster", "Failed to set up cluster certificates")
		return
	}
	c.JSON(http.StatusAccepted, st)
}
