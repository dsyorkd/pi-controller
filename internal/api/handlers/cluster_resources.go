package handlers

import (
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

var (
	apiGroupPattern    = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`)
	apiVersionPattern  = regexp.MustCompile(`^v[0-9]+((alpha|beta)[0-9]+)?$`)
	objectNamePattern  = regexp.MustCompile(`^[A-Za-z0-9][-A-Za-z0-9._:]{0,252}$`)
	resourceKindFormat = regexp.MustCompile(`^[a-z][a-z0-9]{0,62}$`)
)

// resourceRef reads and checks ?group=&version=&resource= (group is empty for core kinds).
func resourceRef(c *gin.Context, from func(string) string) (k8s.ResourceRef, bool) {
	ref := k8s.ResourceRef{Group: from("group"), Version: from("version"), Resource: from("resource")}
	if !apiGroupPattern.MatchString(ref.Group) || !apiVersionPattern.MatchString(ref.Version) || !resourceKindFormat.MatchString(ref.Resource) {
		badRequest(c, "Invalid group, version or resource")
		return ref, false
	}
	return ref, true
}

// objectRef reads the kind, optional namespace and name of one object from the query.
func objectRef(c *gin.Context) (k8s.ResourceRef, string, string, bool) {
	ref, ok := resourceRef(c, c.Query)
	if !ok {
		return ref, "", "", false
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return ref, "", "", false
	}
	name := c.Query("name")
	if !objectNamePattern.MatchString(name) {
		badRequest(c, "Invalid name")
		return ref, "", "", false
	}
	return ref, ns, name, true
}

// ResourceTypes lists the kinds the cluster serves.
func (h *ClusterExplorerHandler) ResourceTypes(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	out, err := h.service.ResourceTypes(c.Request.Context(), id)
	if err != nil {
		h.fail(c, err, "Failed to list resource types")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Resources lists the objects of one kind.
func (h *ClusterExplorerHandler) Resources(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ref, ok := resourceRef(c, c.Query)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.Resources(c.Request.Context(), id, ref, ns)
	if err != nil {
		h.fail(c, err, "Failed to list objects")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Events lists recent events.
func (h *ClusterExplorerHandler) Events(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.Events(c.Request.Context(), id, ns)
	if err != nil {
		h.fail(c, err, "Failed to list events")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// ResourceYAML returns one object as YAML, ready to edit and apply.
func (h *ClusterExplorerHandler) ResourceYAML(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ref, ns, name, ok := objectRef(c)
	if !ok {
		return
	}
	out, err := h.service.ResourceYAML(c.Request.Context(), id, ref, ns, name)
	if err != nil {
		h.fail(c, err, "Failed to read object")
		return
	}
	c.Data(http.StatusOK, "application/yaml", []byte(out))
}

// DeleteResource deletes one object.
func (h *ClusterExplorerHandler) DeleteResource(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ref, ns, name, ok := objectRef(c)
	if !ok {
		return
	}
	if err := h.service.DeleteResource(c.Request.Context(), id, ref, ns, name); err != nil {
		h.fail(c, err, "Failed to delete object")
		return
	}
	h.logger.WithField("cluster_id", id).WithField("kind", ref.Resource).WithField("name", name).Info("Object deleted")
	c.Status(http.StatusNoContent)
}

// ScaleRequest is the body for scaling a workload.
type ScaleRequest struct {
	Replicas *int32 `json:"replicas" binding:"required"`
}

// ScaleResource sets a workload's replica count.
func (h *ClusterExplorerHandler) ScaleResource(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ref, ns, name, ok := objectRef(c)
	if !ok {
		return
	}
	var req ScaleRequest
	if err := c.ShouldBindJSON(&req); err != nil || *req.Replicas < 0 || *req.Replicas > 1000 {
		badRequest(c, "replicas must be between 0 and 1000")
		return
	}
	if err := h.service.ScaleResource(c.Request.Context(), id, ref, ns, name, *req.Replicas); err != nil {
		h.fail(c, err, "Failed to scale")
		return
	}
	c.Status(http.StatusNoContent)
}

// RestartResource does a rolling restart of a workload.
func (h *ClusterExplorerHandler) RestartResource(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ref, ns, name, ok := objectRef(c)
	if !ok {
		return
	}
	if err := h.service.RestartResource(c.Request.Context(), id, ref, ns, name); err != nil {
		h.fail(c, err, "Failed to restart")
		return
	}
	c.Status(http.StatusNoContent)
}

// SchedulableRequest is the body for cordoning a node.
type SchedulableRequest struct {
	Schedulable *bool `json:"schedulable" binding:"required"`
}

// SetNodeSchedulable cordons or uncordons a Kubernetes node.
func (h *ClusterExplorerHandler) SetNodeSchedulable(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	name := c.Param("name")
	if !objectNamePattern.MatchString(name) {
		badRequest(c, "Invalid node name")
		return
	}
	var req SchedulableRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "schedulable is required")
		return
	}
	if err := h.service.SetNodeSchedulable(c.Request.Context(), id, name, *req.Schedulable); err != nil {
		h.fail(c, err, "Failed to change the node")
		return
	}
	c.Status(http.StatusNoContent)
}
