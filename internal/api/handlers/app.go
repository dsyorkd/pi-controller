package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// AppHandler deploys catalog apps onto nodes.
type AppHandler struct {
	service *services.AppService
	logger  logger.Interface
}

// NewAppHandler creates an app handler. A nil service answers 501.
func NewAppHandler(service *services.AppService, log logger.Interface) *AppHandler {
	return &AppHandler{service: service, logger: log.WithField("handler", "app")}
}

// DeployAppRequest is the body for deploying an app.
type DeployAppRequest struct {
	// Settings are app-specific, for example password, timezone and web_port
	// for Pi-hole. Leave password out to have one generated.
	Settings map[string]string `json:"settings"`
}

// AppEndpointView is a port the app listens on.
type AppEndpointView struct {
	Name     string `json:"name"`
	Port     int32  `json:"port"`
	Protocol string `json:"protocol"`
}

// AppStatusView is an app's state on a node.
type AppStatusView struct {
	App       string            `json:"app"`
	NodeID    uint              `json:"node_id"`
	Phase     string            `json:"phase"`
	Message   string            `json:"message,omitempty"`
	Image     string            `json:"image,omitempty"`
	Endpoints []AppEndpointView `json:"endpoints"`
}

func (h *AppHandler) ids(c *gin.Context) (uint, string, bool) {
	if h.service == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "App deployment is not enabled on this controller"})
		return 0, "", false
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid node ID"})
		return 0, "", false
	}
	return uint(id), c.Param("app"), true
}

// Status reports the app's phase, such as running or failed, and its ports.
func (h *AppHandler) Status(c *gin.Context) {
	nodeID, app, ok := h.ids(c)
	if !ok {
		return
	}
	st, err := h.service.Status(c.Request.Context(), nodeID, app)
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to read app status")
		return
	}
	view := AppStatusView{
		App: app, NodeID: nodeID, Phase: phaseName(st.Phase.String()),
		Message: st.Message, Image: st.Image, Endpoints: []AppEndpointView{},
	}
	for _, e := range st.Endpoints {
		view.Endpoints = append(view.Endpoints, AppEndpointView{Name: e.Name, Port: e.Port, Protocol: e.Protocol})
	}
	c.JSON(http.StatusOK, view)
}

// Deploy starts deploying the app and answers 202. The response carries the
// settings used, including a generated password, which is shown only here.
func (h *AppHandler) Deploy(c *gin.Context) {
	nodeID, app, ok := h.ids(c)
	if !ok {
		return
	}
	var req DeployAppRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
			return
		}
	}
	used, err := h.service.Deploy(c.Request.Context(), nodeID, app, req.Settings)
	if err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to deploy app")
		return
	}
	h.logger.WithFields(map[string]interface{}{"node_id": nodeID, "app": app}).Info("App deploy started")
	c.JSON(http.StatusAccepted, gin.H{"app": app, "node_id": nodeID, "settings": used})
}

// Remove starts removing the app. ?purge=true also deletes its stored data.
func (h *AppHandler) Remove(c *gin.Context) {
	nodeID, app, ok := h.ids(c)
	if !ok {
		return
	}
	if err := h.service.Remove(c.Request.Context(), nodeID, app, c.Query("purge") == "true"); err != nil {
		respondServiceError(c, h.logger, err, "Node", "Failed to remove app")
		return
	}
	h.logger.WithFields(map[string]interface{}{"node_id": nodeID, "app": app}).Info("App removal started")
	c.JSON(http.StatusAccepted, gin.H{"app": app, "node_id": nodeID})
}

// phaseName turns APP_PHASE_RUNNING into running.
func phaseName(enum string) string {
	return strings.ToLower(strings.TrimPrefix(enum, "APP_PHASE_"))
}
