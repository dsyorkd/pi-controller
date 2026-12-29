package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// restoreRequest is the body of a request about restore points: the restore point to go back to and the packages.
type restoreRequest struct {
	Ref      string   `json:"ref"`
	Packages []string `json:"packages"`
}

// PackageVersions says what is installed, what an upgrade would bring and whether the installed version could be
// put back. ?names=a,b asks about named packages; without it, the packages with an upgrade waiting. Admin only.
func (h *NodeSystemHandler) PackageVersions(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var names []string
	if q := strings.TrimSpace(c.Query("names")); q != "" {
		names = strings.Split(q, ",")
	}
	out, err := h.service.PackageVersions(c.Request.Context(), id, names)
	if h.fail(c, err, "Failed to read the package versions") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// RestorePoints lists the restore points kept on the node and the state of the latest save. Admin only.
func (h *NodeSystemHandler) RestorePoints(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	out, err := h.service.RestorePoints(c.Request.Context(), id)
	if h.fail(c, err, "Failed to list the restore points") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// SaveRestorePoint starts saving a restore point. It can take minutes, so it answers at once and the list shows how
// it went. Admin only, audited.
func (h *NodeSystemHandler) SaveRestorePoint(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req restoreRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a list of packages, or nothing for every upgradable package"})
			return
		}
	}
	if h.fail(c, h.service.SaveRestorePoint(c.Request.Context(), id, req.Packages, middleware.GetUsername(c)), "Failed to save the restore point") {
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"state": "running"})
}

// PreviewRestore shows what going back to a restore point would do, without doing it. Admin only.
func (h *NodeSystemHandler) PreviewRestore(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req restoreRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a restore point and a list of packages"})
		return
	}
	out, err := h.service.PreviewRestore(c.Request.Context(), id, req.Ref, req.Packages)
	if h.fail(c, err, "Failed to preview going back") {
		return
	}
	c.JSON(http.StatusOK, out)
}

// StartRestore puts packages back to the versions in a restore point. Its job is followed like any package job.
// Admin only, audited.
func (h *NodeSystemHandler) StartRestore(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	var req restoreRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationFailed, "message": "send a restore point and a list of packages"})
		return
	}
	job, err := h.service.StartRestore(c.Request.Context(), id, req.Ref, req.Packages, middleware.GetUsername(c))
	if h.fail(c, err, "Failed to go back to the restore point") {
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"job_id": job})
}

// restoreChangeFail answers 409 with needs_confirm, so the page can ask the person and send the request again.
func (h *NodeSystemHandler) restoreChangeFail(c *gin.Context, err error, message string) bool {
	var need *services.ConfirmRequiredError
	if errors.As(err, &need) {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict", "message": need.Message, "needs_confirm": true})
		return true
	}
	return h.fail(c, err, message)
}

// UnpinRestorePoint lets a held restore point be pruned again. A rollout that may still need it asks for a confirmation
// (?confirm=true). Admin only, audited.
func (h *NodeSystemHandler) UnpinRestorePoint(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	err := h.service.UnpinRestorePoint(c.Request.Context(), id, c.Param("ref"), c.Query("confirm") == "true", middleware.GetUsername(c))
	if h.restoreChangeFail(c, err, "Failed to unpin the restore point") {
		return
	}
	c.Status(http.StatusNoContent)
}

// DeleteRestorePoint deletes a restore point and its saved files. A rollout that may still need it asks for a
// confirmation (?confirm=true). Admin only, audited.
func (h *NodeSystemHandler) DeleteRestorePoint(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, ok := parseID(c, "node")
	if !ok {
		return
	}
	err := h.service.DeleteRestorePoint(c.Request.Context(), id, c.Param("ref"), c.Query("confirm") == "true", middleware.GetUsername(c))
	if h.restoreChangeFail(c, err, "Failed to delete the restore point") {
		return
	}
	c.Status(http.StatusNoContent)
}
