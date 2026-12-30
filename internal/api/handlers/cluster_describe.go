package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// DescribePod returns a pod's containers, conditions and events.
func (h *ClusterExplorerHandler) DescribePod(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, name, ok := podRef(c)
	if !ok {
		return
	}
	out, err := h.service.DescribePod(c.Request.Context(), id, ns, name)
	if err != nil {
		h.fail(c, err, "Failed to describe pod")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// DescribeNode returns a Kubernetes node's capacity, requests and pods.
func (h *ClusterExplorerHandler) DescribeNode(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	name := c.Param("name")
	if !objectNamePattern.MatchString(name) {
		badRequest(c, "Invalid node name")
		return
	}
	out, err := h.service.DescribeNode(c.Request.Context(), id, name)
	if err != nil {
		h.fail(c, err, "Failed to describe node")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// DescribeWorkload returns a Deployment, StatefulSet or DaemonSet with its pods and rollout state.
func (h *ClusterExplorerHandler) DescribeWorkload(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	kind := c.Param("kind")
	if kind != "Deployment" && kind != "StatefulSet" && kind != "DaemonSet" {
		badRequest(c, "kind must be Deployment, StatefulSet or DaemonSet")
		return
	}
	ns, name, ok := podRef(c)
	if !ok {
		return
	}
	out, err := h.service.DescribeWorkload(c.Request.Context(), id, kind, ns, name)
	if err != nil {
		h.fail(c, err, "Failed to describe workload")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}
