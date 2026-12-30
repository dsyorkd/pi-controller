package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// NodeUsage returns what each Kubernetes node uses right now.
func (h *ClusterExplorerHandler) NodeUsage(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	out, err := h.service.NodeUsage(c.Request.Context(), id)
	if err != nil {
		h.fail(c, err, "Failed to read node usage")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// PodUsage returns what each pod uses right now.
func (h *ClusterExplorerHandler) PodUsage(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.PodUsage(c.Request.Context(), id, ns)
	if err != nil {
		h.fail(c, err, "Failed to read pod usage")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}
