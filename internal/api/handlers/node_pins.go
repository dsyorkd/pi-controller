package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// PinStatus is how far the pinning of members' public keys has got.
type PinStatus struct {
	Pinned   []services.PinInfo `json:"pinned"`
	Missing  []string           `json:"missing"`
	Required bool               `json:"required"`
}

// NodePins is what the routes need to show and require pinned keys.
type NodePins interface {
	Status() (PinStatus, error)
	// Require turns on the rule that every member has a pinned key. It works on the leader only.
	Require() error
}

// NodePinHandler serves the admin routes for pinned member keys.
type NodePinHandler struct {
	pins NodePins
	log  logger.Interface
}

// NewNodePinHandler creates the handler.
func NewNodePinHandler(p NodePins, log logger.Interface) *NodePinHandler {
	return &NodePinHandler{pins: p, log: log}
}

// Status shows which members have a pinned key and whether pins are required.
func (h *NodePinHandler) Status(c *gin.Context) {
	st, err := h.pins.Status()
	if err != nil {
		respondServiceError(c, h.log, err, fleetNodeNoun, "Could not read the pinned keys")
		return
	}
	c.JSON(http.StatusOK, st)
}

// Require turns pins on for every member. It is refused, naming them, while any member has no pin.
func (h *NodePinHandler) Require(c *gin.Context) {
	if err := h.pins.Require(); err != nil {
		if notLeaderResponse(c, err) {
			return
		}
		if errors.Is(err, services.ErrPinsMissing) {
			c.JSON(http.StatusConflict, gin.H{"error": "Conflict", "message": err.Error() + ". A member pins its own key shortly after it starts on a build that knows pins; wait for that, update the member, or remove it."})
			return
		}
		respondServiceError(c, h.log, err, fleetNodeNoun, "Could not require pinned keys")
		return
	}
	h.log.Warn("Pinned keys are now required for every fleet member")
	st, err := h.pins.Status()
	if err != nil {
		respondServiceError(c, h.log, err, fleetNodeNoun, "Pinned keys are required, but their state could not be read")
		return
	}
	c.JSON(http.StatusOK, st)
}
