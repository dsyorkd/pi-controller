package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/fleet"
)

// FleetMembers lists the nodes this node can see through gossip.
type FleetMembers interface {
	Members() []fleet.Member
}

// FleetHandler serves the fleet membership view.
type FleetHandler struct{ members FleetMembers }

// NewFleetHandler returns a handler; members may be nil when gossip is off.
func NewFleetHandler(m FleetMembers) *FleetHandler { return &FleetHandler{members: m} }

// Members returns {"enabled": bool, "members": [...]}.
func (h *FleetHandler) Members(c *gin.Context) {
	if h.members == nil {
		c.JSON(http.StatusOK, gin.H{"enabled": false, "members": []fleet.Member{}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"enabled": true, "members": h.members.Members()})
}
