package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// fleetNodeNoun names what these handlers act on in error responses.
const fleetNodeNoun = "fleet node"

// VoterAdmitter adds a node to the fleet's shared-state group. It works on the
// leader only.
type VoterAdmitter interface {
	AddVoter(id, addr string) error
	AddNonvoter(id, addr string) error
	RemoveServer(id string) error
}

// CertRevoker revokes the fleet certificates issued for a node id.
type CertRevoker interface {
	RevokeNode(id string) (int, error)
}

// VoterHandler lets an admin admit nodes to the fleet's shared state.
type VoterHandler struct {
	voters  VoterAdmitter
	revoker CertRevoker
	log     logger.Interface
}

// NewVoterHandler returns the handler. revoker may be nil.
func NewVoterHandler(v VoterAdmitter, revoker CertRevoker, log logger.Interface) *VoterHandler {
	return &VoterHandler{voters: v, revoker: revoker, log: log}
}

type admitRequest struct {
	ID   string `json:"id" binding:"required"`
	Addr string `json:"addr" binding:"required"`
	// Voter false admits a node that follows without taking part in
	// elections, for small nodes.
	Voter *bool `json:"voter"`
}

// Admit adds a node to the group.
func (h *VoterHandler) Admit(c *gin.Context) {
	var req admitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "id and addr are required"})
		return
	}
	var err error
	if req.Voter != nil && !*req.Voter {
		err = h.voters.AddNonvoter(req.ID, req.Addr)
	} else {
		err = h.voters.AddVoter(req.ID, req.Addr)
	}
	if err != nil {
		respondServiceError(c, h.log, err, fleetNodeNoun, "Could not admit the node to the fleet")
		return
	}
	c.JSON(http.StatusOK, gin.H{"admitted": req.ID})
}

// notLeaderResponse answers a write sent to a node that is not the leader.
func notLeaderResponse(c *gin.Context, err error) bool {
	var nl replicated.ErrNotLeader
	if !errors.As(err, &nl) {
		return false
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Service Unavailable", "message": nl.Error(), "leader": nl.Leader})
	return true
}

// Remove takes a node out of the fleet's shared state and revokes the
// certificates issued for it. It can no longer send writes or take part in the
// group, and enrolling the same id again needs a new token that says so.
func (h *VoterHandler) Remove(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "a node id is required"})
		return
	}
	// Revoke first: if something fails after this, the node is already locked
	// out and removing it again finishes the job.
	revoked := 0
	if h.revoker != nil {
		n, err := h.revoker.RevokeNode(id)
		if err != nil {
			respondServiceError(c, h.log, err, fleetNodeNoun, "The node's certificates could not be revoked, so it was not removed; try again")
			return
		}
		revoked = n
	}
	if err := h.voters.RemoveServer(id); err != nil {
		respondServiceError(c, h.log, err, fleetNodeNoun, "The node's certificates are revoked but it could not be removed from the group; remove it again")
		return
	}
	h.log.WithField("node", id).WithField("revoked", revoked).Warn("Node removed from the fleet")
	c.JSON(http.StatusOK, gin.H{"removed": id, "revoked_certificates": revoked})
}
