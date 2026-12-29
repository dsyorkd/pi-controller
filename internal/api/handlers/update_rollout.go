package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// UpdateRolloutHandler starts and steers cluster updates.
type UpdateRolloutHandler struct {
	svc *services.UpdateService
	log logger.Interface
}

// NewUpdateRolloutHandler creates the handler. A nil service answers 501.
func NewUpdateRolloutHandler(svc *services.UpdateService, log logger.Interface) *UpdateRolloutHandler {
	return &UpdateRolloutHandler{svc: svc, log: log}
}

func (h *UpdateRolloutHandler) ready(c *gin.Context) bool {
	if h.svc != nil {
		return true
	}
	c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "Cluster updates are not available on this controller"})
	return false
}

// fail answers a rollout error. The engine's own refusals are conflicts the person can act on.
func (h *UpdateRolloutHandler) fail(c *gin.Context, err error, message string) {
	switch {
	case errors.Is(err, rollout.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": "rollout not found"})
	case errors.Is(err, rollout.ErrNeedsConfirm):
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "code": "needs_confirm", "message": err.Error()})
	case errors.Is(err, rollout.ErrBusy), errors.Is(err, rollout.ErrNeedsAnswers):
		c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": err.Error()})
	default:
		respondServiceError(c, h.log, err, "rollout", message)
	}
}

// Start plans the update again from what the nodes report now and begins it. The
// body holds the person's choices only, the same as the plan request.
func (h *UpdateRolloutHandler) Start(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var req services.UpdatePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "the request must be JSON with a cluster name"})
		return
	}
	r, err := h.svc.Start(c.Request.Context(), middleware.GetUsername(c), req)
	if err != nil {
		h.fail(c, err, "Could not start the update")
		return
	}
	c.JSON(http.StatusAccepted, r)
}

// List returns the rollouts, newest first; ?active=true leaves out the ones that have ended.
func (h *UpdateRolloutHandler) List(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	rs, err := h.svc.List(c.Query("active") == "true")
	if err != nil {
		h.fail(c, err, "Could not list the updates")
		return
	}
	c.JSON(http.StatusOK, gin.H{"rollouts": rs})
}

// Get returns one rollout with the state of every node.
func (h *UpdateRolloutHandler) Get(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	r, err := h.svc.Get(c.Param("id"))
	if err != nil {
		h.fail(c, err, "Could not read the update")
		return
	}
	c.JSON(http.StatusOK, r)
}

// Resume goes on with a paused rollout after the cluster has been read again.
func (h *UpdateRolloutHandler) Resume(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	r, err := h.svc.Resume(c.Request.Context(), middleware.GetUsername(c), c.Param("id"))
	if err != nil {
		h.fail(c, err, "Could not resume the update")
		return
	}
	c.JSON(http.StatusAccepted, r)
}

// Skip leaves the paused node as it is and moves on.
func (h *UpdateRolloutHandler) Skip(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.svc.Skip(c.Request.Context(), middleware.GetUsername(c), c.Param("id")); err != nil {
		h.fail(c, err, "Could not skip the node")
		return
	}
	c.Status(http.StatusNoContent)
}

// Pause stops the rollout after the node it is on.
func (h *UpdateRolloutHandler) Pause(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.svc.Pause(c.Request.Context(), middleware.GetUsername(c), c.Param("id")); err != nil {
		h.fail(c, err, "Could not pause the update")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"message": "the update stops after the node it is on"})
}

// Abort ends the rollout.
func (h *UpdateRolloutHandler) Abort(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.svc.Abort(c.Request.Context(), middleware.GetUsername(c), c.Param("id")); err != nil {
		h.fail(c, err, "Could not abort the update")
		return
	}
	c.Status(http.StatusNoContent)
}

type nodeRequest struct {
	Node    string `json:"node" binding:"required"`
	Confirm bool   `json:"confirm"`
}

// bindNodeRequest reads the body that names a node; it answers 400 itself when the body is not usable.
func bindNodeRequest(c *gin.Context) (nodeRequest, bool) {
	var req nodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "node is required"})
		return req, false
	}
	return req, true
}

// Rollback undoes one node from its restore point (in the background).
func (h *UpdateRolloutHandler) Rollback(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	req, ok := bindNodeRequest(c)
	if !ok {
		return
	}
	if err := h.svc.Rollback(c.Request.Context(), middleware.GetUsername(c), c.Param("id"), req.Node, req.Confirm); err != nil {
		h.fail(c, err, "Could not roll the node back")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"message": "the node is being rolled back"}) // a body, because the page reads every 2xx answer as JSON
}

// Release gives up the rollback of one node of an ended rollout and lets its restore point go.
func (h *UpdateRolloutHandler) Release(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	req, ok := bindNodeRequest(c)
	if !ok {
		return
	}
	if err := h.svc.ReleaseNode(c.Request.Context(), middleware.GetUsername(c), c.Param("id"), req.Node); err != nil {
		h.fail(c, err, "Could not release the restore point")
		return
	}
	c.Status(http.StatusNoContent)
}

// ClusterRollbackPlan checks every node and returns what putting the whole cluster back would do, and what a person must
// confirm before it starts. It changes nothing.
func (h *UpdateRolloutHandler) ClusterRollbackPlan(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	p, err := h.svc.ClusterRollbackPlan(c.Request.Context(), c.Param("id"))
	if err != nil {
		h.fail(c, err, "Could not plan the cluster rollback")
		return
	}
	c.JSON(http.StatusOK, p)
}

type clusterRollbackRequest struct {
	Cluster      string `json:"cluster" binding:"required"`
	SnapshotUnix int64  `json:"snapshot_unix" binding:"required"`
}

// ClusterRollback puts the whole cluster back, in the background, once the person has confirmed the cluster's name and
// the snapshot time the plan showed.
func (h *UpdateRolloutHandler) ClusterRollback(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var req clusterRollbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "cluster and snapshot_unix are required: the cluster's name and the snapshot time the plan showed"})
		return
	}
	if err := h.svc.ClusterRollback(c.Request.Context(), middleware.GetUsername(c), c.Param("id"), req.Cluster, req.SnapshotUnix); err != nil {
		h.fail(c, err, "Could not start the cluster rollback")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"message": "the cluster is being put back; the cluster's API is down while this runs"})
}

// ClusterRollbackCancel gives up a cluster rollback that stopped before any data moved.
func (h *UpdateRolloutHandler) ClusterRollbackCancel(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.svc.ClusterRollbackCancel(c.Request.Context(), middleware.GetUsername(c), c.Param("id")); err != nil {
		h.fail(c, err, "Could not cancel the cluster rollback")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"message": "the servers that were stopped are being started again"})
}
