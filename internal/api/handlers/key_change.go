package handlers

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/fleet/staged"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// KeyChanger is what the routes need from the controller to change the sign-in signing key on a running fleet.
type KeyChanger interface {
	// Start begins a change; now drops the old key at the switch instead of keeping it until the change finishes.
	Start(now bool) error
	Status() (keychange.Status, error)
	Abort() error
	Without(ids ...string) error
}

// KeyChangeHandler serves the admin routes for changing one of the fleet's shared keys.
type KeyChangeHandler struct {
	keys   KeyChanger
	log    logger.Interface
	name   string // what the key is called in messages
	stored bool   // the key seals stored values, so the change ends with a reseal and nobody signs in again
}

// NewKeyChangeHandler creates the handler for the sign-in signing key.
func NewKeyChangeHandler(k KeyChanger, log logger.Interface) *KeyChangeHandler {
	return &KeyChangeHandler{keys: k, log: log, name: "sign-in signing key"}
}

// NewStoredKeyChangeHandler creates the handler for the key that seals stored secrets.
func NewStoredKeyChangeHandler(k KeyChanger, log logger.Interface) *KeyChangeHandler {
	return &KeyChangeHandler{keys: k, log: log, name: "key that seals stored secrets", stored: true}
}

type keyStartRequest struct {
	// Now drops the old key at the switch, not when the change finishes. Use it after a compromise.
	Now bool `json:"now"`
}

// keyStatusView is the status as the API shows it. It never holds a key.
type keyStatusView struct {
	Running      bool     `json:"running"`
	Phase        string   `json:"phase,omitempty"`
	Members      []string `json:"members,omitempty"`
	Late         []string `json:"late,omitempty"`
	Now          bool     `json:"now,omitempty"`
	OldKeyUntil  string   `json:"old_key_until,omitempty"`
	AgeSeconds   int64    `json:"age_seconds,omitempty"`
	Overdue      bool     `json:"overdue,omitempty"`
	OverdueAfter string   `json:"overdue_after,omitempty"`
}

func keyView(st keychange.Status, stored bool) keyStatusView {
	if !st.Running {
		return keyStatusView{}
	}
	v := keyStatusView{Running: true, Phase: string(st.Phase), Members: st.Members, Late: st.Late, Now: st.Now,
		AgeSeconds: int64(st.Age / time.Second), Overdue: st.Overdue}
	switch {
	case stored:
		v.OldKeyUntil = "the change finishes, after every member has sealed its values again under the new key; nobody has to sign in again"
	case st.Now:
		v.OldKeyUntil = "the switch (members that have not switched yet refuse tokens made after it, and the other way round, until they have); everyone has to sign in again once the change is over"
	default:
		v.OldKeyUntil = "the change finishes; everyone has to sign in again then"
	}
	if st.Overdue {
		v.OverdueAfter = staged.OverdueAfter.String()
	}
	return v
}

// Start begins a change of the signing key. Only the leader can; on another node it says so.
func (h *KeyChangeHandler) Start(c *gin.Context) {
	var req keyStartRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if err := h.keys.Start(req.Now); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Warn("A change of a shared key was started", "key", h.name, "by", middleware.GetUsername(c), "now", req.Now)
	h.Status(c)
}

// Status says how far a change has got and which members it waits for.
func (h *KeyChangeHandler) Status(c *gin.Context) {
	st, err := h.keys.Status()
	if err != nil {
		h.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, keyView(st, h.stored))
}

// Abort ends a change that has not reached the switch.
func (h *KeyChangeHandler) Abort(c *gin.Context) {
	if err := h.keys.Abort(); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Warn("A change of a shared key was aborted", "key", h.name, "by", middleware.GetUsername(c))
	c.JSON(http.StatusOK, keyStatusView{})
}

// Without drops members from a running change so it can finish without them.
func (h *KeyChangeHandler) Without(c *gin.Context) {
	var req secretWithoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.keys.Without(req.IDs...); err != nil {
		h.fail(c, err)
		return
	}
	h.log.Warn("Members were dropped from a change of a shared key", "key", h.name, "by", middleware.GetUsername(c), "members", req.IDs)
	h.Status(c)
}

func (h *KeyChangeHandler) fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, keychange.ErrNotLeader):
		c.JSON(http.StatusConflict, gin.H{"error": "only the leader can do this; send it to the node that leads the fleet"})
	case errors.Is(err, keychange.ErrRunning):
		c.JSON(http.StatusConflict, gin.H{"error": "a change of the " + h.name + " is already running"})
	case errors.Is(err, keychange.ErrNoChange):
		c.JSON(http.StatusNotFound, gin.H{"error": "no change of the " + h.name + " is running"})
	case errors.Is(err, keychange.ErrTooLate):
		c.JSON(http.StatusConflict, gin.H{"error": "the change is past the switch and cannot be aborted; drop the members it waits for instead"})
	case errors.Is(err, keychange.ErrStale):
		c.JSON(http.StatusConflict, gin.H{"error": "the fleet changed while this was being done; read the status and try again"})
	default:
		h.log.Error("Change of a shared key failed", "key", h.name, "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	}
}
