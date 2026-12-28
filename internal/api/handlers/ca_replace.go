package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/services"
)

// caReplaceNoun names the replacement of the root in error answers.
const caReplaceNoun = "CA replacement"

// replaceBody is the body for POST /ca/replacement.
type replaceBody struct {
	// Stolen says the root's key was stolen or may have been: the replacement is faster, never widens the limits, and
	// invalidates the join tokens nobody has used yet.
	Stolen bool `json:"stolen"`
}

// ReplaceStatus returns the replacement of the root that is under way (admin), or 404 when there is none. It shows
// the new root's fingerprint, which is public once the root is handed out for trust.
func (h *CAHandler) ReplaceStatus(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.svc.ReplaceStatus()
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to read the replacement")
		return
	}
	if st == nil {
		respondServiceError(c, h.logger, services.ErrNoReplacement, caReplaceNoun, "")
		return
	}
	c.JSON(http.StatusOK, st)
}

// ReplaceStart makes a new root beside the current one (admin). Nothing is signed with it yet.
func (h *CAHandler) ReplaceStart(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body replaceBody
	if !bindOptionalJSON(c, &body) {
		return
	}
	mode := services.ReplacePlanned
	if body.Stolen {
		mode = services.ReplaceStolen
	}
	st, err := h.svc.StartReplacement(decider(c), mode)
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to start the replacement")
		return
	}
	h.logger.WithField("mode", st.Mode).WithField("new", st.NewFingerprint).Warn("A replacement of the CA root was started")
	c.JSON(http.StatusCreated, st)
}

// ReplaceAbort drops the new root while nothing has been signed with it (admin).
func (h *CAHandler) ReplaceAbort(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	if err := h.svc.AbortReplacement(); err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to drop the replacement")
		return
	}
	c.Status(http.StatusNoContent)
}

// ReplaceSwitch makes the new root the one that signs (admin).
func (h *CAHandler) ReplaceSwitch(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.svc.SwitchReplacement(decider(c))
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to switch to the new root")
		return
	}
	h.logger.WithField("new", st.NewFingerprint).Warn("The CA now signs with the new root")
	c.JSON(http.StatusOK, st)
}

// ReplaceSwitchBack returns signing to the old root, in a planned replacement before the old root is retired (admin).
func (h *CAHandler) ReplaceSwitchBack(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	st, err := h.svc.SwitchBack()
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to go back to the old root")
		return
	}
	h.logger.WithField("old", st.OldFingerprint).Warn("The CA signs with the old root again")
	c.JSON(http.StatusOK, st)
}

// ReplaceRetire destroys the old root's key and ends the replacement (admin). It cannot be undone, so the body must
// carry the old root's fingerprint, and it is refused while anything still depends on the old root.
func (h *CAHandler) ReplaceRetire(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body struct {
		OldFingerprint string `json:"old_fingerprint"`
	}
	if !bindOptionalJSON(c, &body) {
		return
	}
	st, err := h.svc.RetireOldRoot(decider(c), body.OldFingerprint)
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to retire the old root")
		return
	}
	h.logger.WithField("old", st.OldFingerprint).WithField("new", st.NewFingerprint).Warn("The old CA root was retired")
	c.JSON(http.StatusOK, st)
}
