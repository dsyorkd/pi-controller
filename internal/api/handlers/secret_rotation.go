package handlers

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/rotation"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// SecretRotator is what the routes need from the controller to change the fleet secret on a running fleet.
type SecretRotator interface {
	Start(rotation.StartOptions) error
	Status() (rotation.Status, error)
	Abort() error
	Without(ids ...string) error
	// Export returns the current fleet secret after writing who asked for it to the audit file.
	Export(who string) (secret string, generation int, err error)
}

// SecretRotationHandler serves the admin routes for changing the fleet secret.
type SecretRotationHandler struct {
	rot SecretRotator
	log logger.Interface
}

// NewSecretRotationHandler creates the handler.
func NewSecretRotationHandler(r SecretRotator, log logger.Interface) *SecretRotationHandler {
	return &SecretRotationHandler{rot: r, log: log}
}

type secretStartRequest struct {
	// Revoke are members cut off first (removed from the group, certificates revoked) and left out of the change.
	Revoke []string `json:"revoke"`
	// Without are members left out of the change without revoking them.
	Without []string `json:"without"`
}

type secretWithoutRequest struct {
	IDs []string `json:"ids" binding:"required,min=1"`
}

// secretStatusView is the status as the API shows it. It never holds a secret.
type secretStatusView struct {
	Running      bool     `json:"running"`
	Epoch        int      `json:"epoch,omitempty"`
	Phase        string   `json:"phase,omitempty"`
	Members      []string `json:"members,omitempty"`
	Late         []string `json:"late,omitempty"`
	AgeSeconds   int64    `json:"age_seconds,omitempty"`
	Overdue      bool     `json:"overdue,omitempty"`
	OverdueAfter string   `json:"overdue_after,omitempty"`
}

// Start begins a change of the fleet secret. Only the leader can; on another node it says so.
func (h *SecretRotationHandler) Start(c *gin.Context) {
	var req secretStartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.rot.Start(rotation.StartOptions{Revoke: req.Revoke, Without: req.Without}); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Info("A change of the fleet secret was started", "by", middleware.GetUsername(c))
	h.Status(c)
}

// Status says how far a change has got and which members it waits for.
func (h *SecretRotationHandler) Status(c *gin.Context) {
	st, err := h.rot.Status()
	if err != nil {
		h.fail(c, err)
		return
	}
	v := secretStatusView{Running: st.Running}
	if st.Running {
		v = secretStatusView{Running: true, Epoch: st.Epoch, Phase: string(st.Phase), Members: st.Members, Late: st.Late,
			AgeSeconds: int64(st.Age / time.Second), Overdue: st.Overdue}
		if st.Overdue {
			v.OverdueAfter = rotation.OverdueAfter.String()
		}
	}
	c.JSON(http.StatusOK, v)
}

// Abort ends a change that has not reached the switch.
func (h *SecretRotationHandler) Abort(c *gin.Context) {
	if err := h.rot.Abort(); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Warn("A change of the fleet secret was aborted", "by", middleware.GetUsername(c))
	c.JSON(http.StatusOK, secretStatusView{})
}

// Without drops members from a running change so it can finish without them.
func (h *SecretRotationHandler) Without(c *gin.Context) {
	var req secretWithoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.rot.Without(req.IDs...); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Warn("Members were dropped from a change of the fleet secret", "by", middleware.GetUsername(c), "members", req.IDs)
	h.Status(c)
}

// Export answers with the current fleet secret. It is a POST so no cache or log of GET requests keeps it, it needs an
// admin sign-in, and each call is written to the audit file before the secret is sent.
func (h *SecretRotationHandler) Export(c *gin.Context) {
	who := middleware.GetUsername(c)
	secret, gen, err := h.rot.Export(who)
	if err != nil {
		h.log.Error("The fleet secret was not exported", "by", who, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the export could not be written to the audit file, so it was not done"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"secret": secret, "generation": gen})
}

func (h *SecretRotationHandler) fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, rotation.ErrNotLeader):
		c.JSON(http.StatusConflict, gin.H{"error": "only the leader can do this; send it to the node that leads the fleet"})
	case errors.Is(err, rotation.ErrRunning):
		c.JSON(http.StatusConflict, gin.H{"error": "a change of the fleet secret is already running"})
	case errors.Is(err, rotation.ErrNoRotation):
		c.JSON(http.StatusNotFound, gin.H{"error": "no change of the fleet secret is running"})
	case errors.Is(err, rotation.ErrTooLate):
		c.JSON(http.StatusConflict, gin.H{"error": "the change is past the switch and cannot be aborted; drop the members it waits for instead"})
	case errors.Is(err, rotation.ErrStale):
		c.JSON(http.StatusConflict, gin.H{"error": "the fleet changed while this was being done; read the status and try again"})
	default:
		h.log.Error("Change of the fleet secret failed", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	}
}
