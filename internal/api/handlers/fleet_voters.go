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

// CompromisedMarker records that a node was removed as compromised, with the generation of the fleet secret that was
// current then, so that changing a key is refused until the fleet secret has moved past it.
type CompromisedMarker interface {
	MarkCompromised(id string) error
}

// VoterHandler lets an admin admit nodes to the fleet's shared state.
type VoterHandler struct {
	voters  VoterAdmitter
	revoker CertRevoker
	marker  CompromisedMarker
	log     logger.Interface
}

// SetCompromisedMarker sets where a removal as compromised is recorded. m may be nil.
func (h *VoterHandler) SetCompromisedMarker(m CompromisedMarker) { h.marker = m }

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
	resp := gin.H{"removed": id, "revoked_certificates": revoked}
	if c.Query("compromised") == "true" {
		if h.marker != nil {
			if err := h.marker.MarkCompromised(id); err != nil {
				respondServiceError(c, h.log, err, fleetNodeNoun, "The node was removed but this could not be recorded, so changing the keys is not held back until the fleet secret changes; remove it again with --compromised")
				return
			}
		}
		resp["not_clean_until"] = CompromisedChecklist(id)
	}
	c.JSON(http.StatusOK, resp)
}

// RenewStep is one thing to renew after a node that held the fleet's secrets was lost or taken over.
type RenewStep struct {
	What string `json:"what"`
	// How is the command to run, empty when there is none yet.
	How string `json:"how,omitempty"`
	// Available is false for a step that cannot be done in this fleet yet: the fleet is not clean until it is done some other way.
	Available bool `json:"available"`
	// Limit says when the command cannot be used, in plain words.
	Limit string `json:"limit,omitempty"`
}

// CompromisedChecklist lists what a removed node could read, and what has to be renewed before the fleet counts as clean.
// Removing a node cuts off its certificates and its place in the group; it does not take back copies it made.
func CompromisedChecklist(id string) []RenewStep {
	return []RenewStep{
		{What: "Change the fleet secret, so that nothing written from now on can be opened with the copy " + id + " holds", How: "pi fleet secret rotate", Available: true},
		{What: "Replace the root of the fleet's certificate authority if " + id + " could open its key (every serving node can unless holders were chosen); the removed node's certificates are revoked, but a copy of the root key would still sign",
			How:       "pi ca replace start --stolen",
			Available: false,
			Limit:     "This works only on a controller that keeps its root to itself. A fleet that shares the root (shared fleet data on) cannot replace it yet: the command is refused with a 409, and the fleet stays not clean until that is built."},
		{What: "Replace the key that sign-ins are made with: it was on " + id + ". Change the fleet secret first; --now signs everyone out at once", How: "pi fleet keys rotate --signing --now", Available: true},
		{What: "Replace the key that seals stored secrets: it was on " + id + ". Change the fleet secret first; every member seals what it holds again", How: "pi fleet keys rotate --stored", Available: true},
		{What: "Change every admin password, and delete join tokens that were not used", How: "the account page, or POST /api/v1/auth/password", Available: true},
		{What: "Give new tokens to the agents and K3s clusters whose tokens " + id + " could read: register those nodes again", Available: false},
		{What: "Wipe and reinstall the machine before it is used again", Available: true},
	}
}
