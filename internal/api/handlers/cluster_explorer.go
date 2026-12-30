package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

var k8sNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// maxLogTail bounds how many log lines one request may ask for.
const maxLogTail = 5000

// ClusterExplorerHandler serves the inside of a cluster: kubeconfig, pods,
// logs, manifests and Helm charts.
type ClusterExplorerHandler struct {
	service *services.ClusterExplorer
	logger  logger.Interface
}

// NewClusterExplorerHandler creates the handler. A nil service answers 501.
func NewClusterExplorerHandler(service *services.ClusterExplorer, log logger.Interface) *ClusterExplorerHandler {
	return &ClusterExplorerHandler{service: service, logger: log.WithField("handler", "cluster-explorer")}
}

// Routes registers the endpoints under /clusters. Reading is for viewers;
// logs can contain secrets, so they and pod deletion need an operator;
// kubeconfig, apply and Helm give full control of the cluster, so they need an admin.
func (h *ClusterExplorerHandler) Routes(g *gin.RouterGroup, role func(string) gin.HandlerFunc) {
	g.GET("/:id/kubeconfig", role("admin"), h.Kubeconfig)
	g.GET("/:id/k8s/namespaces", role("viewer"), h.Namespaces)
	g.GET("/:id/k8s/pods", role("viewer"), h.Pods)
	g.GET("/:id/k8s/workloads", role("viewer"), h.Workloads)
	g.GET("/:id/k8s/services", role("viewer"), h.Services)
	g.GET("/:id/k8s/pods/:namespace/:name/logs", role("operator"), h.Logs)
	g.GET("/:id/k8s/pods/:namespace/:name/logs/stream", role("operator"), h.StreamLogs)
	g.DELETE("/:id/k8s/pods/:namespace/:name", role("operator"), h.DeletePod)
	g.DELETE("/:id/k8s/namespaces/:namespace", role("admin"), h.DeleteProjectNamespace)
	g.POST("/:id/k8s/apply", role("admin"), h.Apply)
	g.GET("/:id/k8s/types", role("viewer"), h.ResourceTypes)
	g.GET("/:id/k8s/objects", role("viewer"), h.Resources)
	g.GET("/:id/k8s/events", role("viewer"), h.Events)
	g.GET("/:id/k8s/metrics/nodes", role("viewer"), h.NodeUsage)
	g.GET("/:id/k8s/metrics/pods", role("viewer"), h.PodUsage)
	g.GET("/:id/k8s/describe/pods/:namespace/:name", role("viewer"), h.DescribePod)
	g.GET("/:id/k8s/describe/nodes/:name", role("viewer"), h.DescribeNode)
	g.GET("/:id/k8s/describe/workloads/:kind/:namespace/:name", role("viewer"), h.DescribeWorkload)
	g.GET("/:id/k8s/object", role("operator"), h.ResourceYAML)
	g.POST("/:id/k8s/object/scale", role("operator"), h.ScaleResource)
	g.POST("/:id/k8s/object/restart", role("operator"), h.RestartResource)
	g.DELETE("/:id/k8s/object", role("admin"), h.DeleteResource)
	g.POST("/:id/k8s/nodes/:name/schedulable", role("admin"), h.SetNodeSchedulable)
	g.GET("/:id/helm/releases", role("viewer"), h.Charts)
	g.POST("/:id/helm/releases", role("admin"), h.InstallChart)
	g.DELETE("/:id/helm/releases/:name", role("admin"), h.RemoveChart)
}

func badRequest(c *gin.Context, msg string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": msg})
}

func (h *ClusterExplorerHandler) clusterID(c *gin.Context) (uint, bool) {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "K3s management is not enabled on this controller"})
		return 0, false
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		badRequest(c, "Invalid cluster ID")
		return 0, false
	}
	return uint(id), true
}

// optionalNamespace reads ?namespace=, where empty means every namespace.
func optionalNamespace(c *gin.Context) (string, bool) {
	ns := c.Query("namespace")
	if ns != "" && !k8sNamePattern.MatchString(ns) {
		badRequest(c, "Invalid namespace")
		return "", false
	}
	return ns, true
}

// podRef reads and checks :namespace and :name.
func podRef(c *gin.Context) (string, string, bool) {
	ns, name := c.Param("namespace"), c.Param("name")
	if !k8sNamePattern.MatchString(ns) || !k8sNamePattern.MatchString(name) {
		badRequest(c, "Invalid namespace or pod name")
		return "", "", false
	}
	return ns, name, true
}

// fail answers a service error. Errors the cluster's API gave (a rejected
// manifest, a pod that does not exist) pass through with their own status.
func (h *ClusterExplorerHandler) fail(c *gin.Context, err error, message string) {
	var apiErr *services.KubeAPIError
	if errors.As(err, &apiErr) {
		status := apiErr.Status
		switch status {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
		default:
			status = http.StatusBadGateway
		}
		c.JSON(status, gin.H{"error": http.StatusText(status), "message": apiErr.Message})
		return
	}
	respondServiceError(c, h.logger, err, "Cluster", message)
}

// Kubeconfig downloads the cluster's admin kubeconfig.
func (h *ClusterExplorerHandler) Kubeconfig(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	raw, err := h.service.Kubeconfig(id)
	if err != nil {
		h.fail(c, err, "Failed to read kubeconfig")
		return
	}
	h.logger.WithField("cluster_id", id).Info("Kubeconfig downloaded")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="cluster-%d-kubeconfig.yaml"`, id))
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/yaml", raw)
}

// Namespaces lists namespaces.
func (h *ClusterExplorerHandler) Namespaces(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	out, err := h.service.Namespaces(c.Request.Context(), id)
	if err != nil {
		h.fail(c, err, "Failed to list namespaces")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Pods lists pods.
func (h *ClusterExplorerHandler) Pods(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.Pods(c.Request.Context(), id, ns)
	if err != nil {
		h.fail(c, err, "Failed to list pods")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Workloads lists deployments, stateful sets and daemon sets.
func (h *ClusterExplorerHandler) Workloads(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.Workloads(c.Request.Context(), id, ns)
	if err != nil {
		h.fail(c, err, "Failed to list workloads")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Services lists Kubernetes Services.
func (h *ClusterExplorerHandler) Services(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, ok := optionalNamespace(c)
	if !ok {
		return
	}
	out, err := h.service.Services(c.Request.Context(), id, ns)
	if err != nil {
		h.fail(c, err, "Failed to list services")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Logs returns the tail of a pod's log as plain text.
func (h *ClusterExplorerHandler) Logs(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, name, ok := podRef(c)
	if !ok {
		return
	}
	container := c.Query("container")
	if container != "" && !k8sNamePattern.MatchString(container) {
		badRequest(c, "Invalid container name")
		return
	}
	tail := int64(200)
	if v := c.Query("tail"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > maxLogTail {
			badRequest(c, fmt.Sprintf("tail must be between 1 and %d", maxLogTail))
			return
		}
		tail = n
	}
	out, err := h.service.Logs(c.Request.Context(), id, ns, name, container, tail)
	if err != nil {
		h.fail(c, err, "Failed to read logs")
		return
	}
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(out))
}

// DeletePod deletes a pod.
func (h *ClusterExplorerHandler) DeletePod(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, name, ok := podRef(c)
	if !ok {
		return
	}
	if err := h.service.DeletePod(c.Request.Context(), id, ns, name); err != nil {
		h.fail(c, err, "Failed to delete pod")
		return
	}
	c.Status(http.StatusNoContent)
}

// ApplyRequest is the body for applying a manifest.
type ApplyRequest struct {
	// Manifest is YAML or JSON with one or more objects.
	Manifest string `json:"manifest" binding:"required"`
	// Namespace is used for objects that name none (default "default").
	Namespace string `json:"namespace"`
}

// Apply applies a manifest to the cluster.
func (h *ClusterExplorerHandler) Apply(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	var req ApplyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "manifest is required")
		return
	}
	if req.Namespace != "" && !k8sNamePattern.MatchString(req.Namespace) {
		badRequest(c, "Invalid namespace")
		return
	}
	applied, err := h.service.Apply(c.Request.Context(), id, req.Manifest, req.Namespace)
	if err != nil {
		// Report what was applied before the failure, so the user knows the state.
		h.fail(c, err, "Failed to apply manifest")
		return
	}
	h.logger.WithField("cluster_id", id).WithField("objects", len(applied)).Info("Manifest applied")
	c.JSON(http.StatusOK, gin.H{"applied": applied})
}

// DeleteProjectNamespace removes a namespace that a project created. It answers 202
// because the cluster empties the namespace in the background.
func (h *ClusterExplorerHandler) DeleteProjectNamespace(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns := c.Param("namespace")
	if !k8sNamePattern.MatchString(ns) {
		badRequest(c, "Invalid namespace")
		return
	}
	if err := h.service.DeleteProjectNamespace(c.Request.Context(), id, ns); err != nil {
		h.fail(c, err, "Failed to remove the project")
		return
	}
	h.logger.WithField("cluster_id", id).WithField("namespace", ns).Info("Project namespace removed")
	c.JSON(http.StatusAccepted, gin.H{"namespace": ns, "status": "removing"})
}

// Charts lists installed Helm charts.
func (h *ClusterExplorerHandler) Charts(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	out, err := h.service.Charts(c.Request.Context(), id)
	if err != nil {
		h.fail(c, err, "Failed to list Helm charts")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// InstallChart installs or upgrades a Helm chart; it answers 202 because the
// install keeps running on the cluster.
func (h *ClusterExplorerHandler) InstallChart(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	var spec k8s.HelmChartSpec
	if err := c.ShouldBindJSON(&spec); err != nil {
		badRequest(c, "name and chart are required")
		return
	}
	if err := k8s.ValidateHelmChart(&spec); err != nil {
		badRequest(c, err.Error())
		return
	}
	if err := h.service.InstallChart(c.Request.Context(), id, spec); err != nil {
		h.fail(c, err, "Failed to install Helm chart")
		return
	}
	h.logger.WithField("cluster_id", id).WithField("release", spec.Name).Info("Helm chart install requested")
	c.JSON(http.StatusAccepted, gin.H{"name": spec.Name, "status": "installing"})
}

// RemoveChart uninstalls a Helm chart.
func (h *ClusterExplorerHandler) RemoveChart(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	name := c.Param("name")
	if !k8sNamePattern.MatchString(name) {
		badRequest(c, "Invalid release name")
		return
	}
	if err := h.service.RemoveChart(c.Request.Context(), id, name); err != nil {
		h.fail(c, err, "Failed to remove Helm chart")
		return
	}
	c.Status(http.StatusNoContent)
}
