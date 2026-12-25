package services

import (
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// The join flows below run when the fleet shares its state. Each one sends the
// change through the replicator and then reads the result back from this node's
// own database, which has applied it by the time the call returns.

func (s *JoinService) createTokenReplicated(jt *models.JoinToken) (*models.JoinToken, error) {
	err := s.repl.Replicate(replicated.Command{Type: replicated.CmdTokenCreate, Token: &replicated.TokenRecord{
		Hash: jt.TokenHash, Description: jt.Description, ExpiresAt: jt.ExpiresAt, AllowReplace: jt.AllowReplace,
	}})
	if err != nil {
		return nil, errors.Wrap(err, "failed to create join token")
	}
	var out models.JoinToken
	if err := s.db.DB().Where("token_hash = ?", jt.TokenHash).First(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

// joinReplicated spends the token first. The log orders racing uses, so only
// one wins on every node.
func (s *JoinService) joinReplicated(req JoinRequest, agentToken string) (*JoinResult, bool, error) {
	// Refuse a takeover before the token is spent, so a refusal does not burn it.
	allow, live := liveToken(s.db.DB(), req.Token)
	if !live {
		return nil, false, errors.Wrap(ErrUnauthorized, "invalid or expired join token")
	}
	req.Replace = allow
	existing, err := registeredNode(s.db.DB(), req.MACAddress)
	if err != nil {
		return nil, false, err
	}
	if err := checkReplace(existing, req.Replace, false); err != nil {
		return nil, false, err
	}
	// The token is spent and the node stored in one step in the log, so a join
	// that cannot be stored (a name already taken) does not burn the token, and
	// the log orders racing uses so only one wins on every node.
	ident := identityFor(req, agentToken, existing, req.Replace)
	err = s.repl.Replicate(replicated.Command{Type: replicated.CmdTokenUse, Key: hashToken(req.Token), Now: time.Now().UTC(), Node: &ident})
	switch {
	case errors.Is(err, replicated.ErrTokenUnavailable):
		return nil, false, ErrUnauthorized
	case err != nil && strings.Contains(err.Error(), replicated.ErrKnownNode.Error()):
		return nil, false, fmt.Errorf("%w: this machine is already registered. Ask an admin to confirm the replacement", ErrConflict)
	case err != nil:
		return nil, false, uniqueToExists(err)
	}
	var node models.Node
	if err := s.db.DB().Where("mac_address = ?", models.CanonicalMAC(req.MACAddress)).First(&node).Error; err != nil {
		return nil, false, err
	}
	return &JoinResult{Node: &node, AgentToken: agentToken}, existing == nil, nil
}

// identityFor is the node a join stores: Guard stops a join that did not get
// permission from taking over a known machine, and a confirmed replacement is
// marked TLS-only.
func identityFor(req JoinRequest, agentToken string, existing *models.Node, replace bool) replicated.NodeIdentity {
	return replicated.NodeIdentity{
		Name: req.Name, IPAddress: req.IPAddress, MACAddress: req.MACAddress, Architecture: req.Architecture,
		Model: req.Model, SerialNumber: req.SerialNumber, CPUCores: req.CPUCores, Memory: req.Memory,
		AgentToken: agentToken, Guard: !req.self, Replace: replace, TLSOnly: existing != nil && replace && !req.self,
	}
}

// replicateIdentity shares a node's identity and returns the stored node.
func (s *JoinService) replicateIdentity(req JoinRequest, agentToken string) (*models.Node, bool, error) {
	existing, err := registeredNode(s.db.DB(), req.MACAddress)
	if err != nil {
		return nil, false, err
	}
	if err := checkReplace(existing, req.Replace, req.self); err != nil {
		return nil, false, err
	}
	before := int64(0)
	if existing != nil {
		before = 1
	}
	ident := identityFor(req, agentToken, existing, req.Replace)
	err = s.repl.Replicate(replicated.Command{Type: replicated.CmdNodeUpsert, Node: &ident})
	if err != nil && strings.Contains(err.Error(), replicated.ErrKnownNode.Error()) {
		return nil, false, fmt.Errorf("%w: this machine is already registered. Ask an admin to confirm the replacement", ErrConflict)
	}
	if err != nil {
		return nil, false, err
	}
	var node models.Node
	if err := s.db.DB().Where("mac_address = ?", req.MACAddress).First(&node).Error; err != nil {
		return nil, false, err
	}
	return &node, before == 0, nil
}

func (s *JoinService) createRequestReplicated(jr *models.JoinRequest, remoteAddr string) (*models.JoinRequest, error) {
	if err := checkRequestCaps(s.db.DB(), remoteAddr); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if err := s.repl.Replicate(replicated.Command{Type: replicated.CmdRequestPurge, Now: now}); err != nil {
		return nil, err
	}
	err := s.repl.Replicate(replicated.Command{Type: replicated.CmdRequestCreate, Request: &replicated.RequestRecord{
		PollHash: jr.PollHash, Code: jr.Code, Status: jr.Status, Name: jr.Name, IPAddress: jr.IPAddress,
		MACAddress: jr.MACAddress, Architecture: jr.Architecture, Model: jr.Model, SerialNumber: jr.SerialNumber,
		CPUCores: jr.CPUCores, Memory: jr.Memory, RemoteAddr: jr.RemoteAddr, ExpiresAt: jr.ExpiresAt,
		AgentCertFingerprint: jr.AgentCertFingerprint,
	}})
	if err != nil {
		return nil, err
	}
	var out models.JoinRequest
	if err := s.db.DB().Where("poll_hash = ?", jr.PollHash).First(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *JoinService) approveReplicated(id uint, replace bool) (*Approval, error) {
	agentToken, err := randomToken("")
	if err != nil {
		return nil, err
	}
	jr, err := s.pendingRequest(s.db.DB(), id)
	if err != nil {
		return nil, err
	}
	req := JoinRequest{
		Name: jr.Name, IPAddress: jr.IPAddress, MACAddress: jr.MACAddress, Architecture: jr.Architecture,
		Model: jr.Model, SerialNumber: jr.SerialNumber, CPUCores: jr.CPUCores, Memory: jr.Memory, Replace: replace,
	}
	existing, err := registeredNode(s.db.DB(), req.MACAddress)
	if err != nil {
		return nil, err
	}
	if err := checkReplace(existing, req.Replace, false); err != nil {
		return nil, err
	}
	// A replacement with a new MAC address that the admin approved to take over the node of the same name.
	req.ReplaceByName = replace
	named, err := takeoverByName(s.db.DB(), req, existing)
	if err != nil {
		return nil, err
	}
	if named != nil {
		// Moving a record to another MAC address needs a command that a node on an older build would apply as
		// something else, and nodes cannot yet tell the leader which commands they understand. Until they can,
		// refuse rather than let the nodes end up with different data.
		return nil, fmt.Errorf("%w: moving the node %q to a new MAC address is not available while the fleet shares its state, because a node on an older build would apply it differently. Remove the old node first, then approve this request as a new node", ErrConflict, named.Name)
	}
	if existing == nil {
		if err := checkNameFree(s.db.DB(), req.Name); err != nil {
			return nil, err
		}
	}
	isNew := existing == nil
	// The node is stored and the request approved in one step in the log: a
	// request denied in the meantime, or a node that cannot be stored, leaves
	// nothing behind, and two admins approving at once cannot store one token
	// and hand out another.
	ident := identityFor(req, agentToken, existing, replace)
	err = s.repl.Replicate(replicated.Command{Type: replicated.CmdRequestApprove, Node: &ident, Request: &replicated.RequestRecord{
		PollHash: jr.PollHash, AgentToken: agentToken, NodeMAC: jr.MACAddress,
	}})
	switch {
	case errors.Is(err, replicated.ErrRequestNotPending):
		return nil, errors.Wrap(ErrConflict, "that join request is no longer waiting")
	case err != nil && strings.Contains(err.Error(), replicated.ErrKnownNode.Error()):
		return nil, fmt.Errorf("%w: this machine is already registered. Ask an admin to confirm the replacement", ErrConflict)
	case err != nil:
		return nil, uniqueToExists(err)
	}
	var node models.Node
	if err := s.db.DB().Where("mac_address = ?", models.CanonicalMAC(req.MACAddress)).First(&node).Error; err != nil {
		return nil, err
	}
	cleared, err := s.recordPin(node.ID, jr.AgentCertFingerprint, !isNew)
	if err != nil {
		return nil, err
	}
	s.log.WithFields(map[string]interface{}{"request_id": id, "node_id": node.ID, "node": node.Name, "replaced": replace && !isNew}).Info("Join request approved")
	if isNew {
		s.publish(TopicNodes, EventNodeCreated, &node)
	} else {
		s.publish(TopicNodes, EventNodeUpdated, &node)
	}
	return &Approval{Node: &node, PinCleared: cleared}, nil
}

func (s *JoinService) denyReplicated(id uint) error {
	jr, err := s.pendingRequest(s.db.DB(), id)
	if err != nil {
		return err
	}
	err = s.repl.Replicate(replicated.Command{Type: replicated.CmdRequestDeny, Key: jr.PollHash})
	if errors.Is(err, replicated.ErrRequestNotPending) {
		return errors.Wrap(ErrConflict, "that join request is no longer waiting")
	}
	if err == nil {
		s.log.WithField("request_id", id).Info("Join request denied")
	}
	return err
}

// pollReplicated answers from this node's copy of the request. The agent token
// is handed over once: the delivery is replicated so no node keeps a copy.
func (s *JoinService) pollReplicated(pollToken string) (*JoinPoll, error) {
	var jr models.JoinRequest
	if err := s.db.DB().Where("poll_hash = ?", hashToken(pollToken)).First(&jr).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	switch {
	case jr.Status == models.JoinRequestDenied:
		return &JoinPoll{Status: models.JoinRequestDenied}, nil
	case jr.Status == models.JoinRequestPending && !jr.ExpiresAt.After(time.Now()):
		return &JoinPoll{Status: "expired"}, nil
	case jr.Status == models.JoinRequestPending:
		return &JoinPoll{Status: models.JoinRequestPending}, nil
	case jr.Delivered || jr.NodeID == nil:
		return &JoinPoll{Status: models.JoinRequestApproved, Collected: true}, nil
	}
	var node models.Node
	if err := s.db.DB().First(&node, *jr.NodeID).Error; err != nil {
		return nil, err
	}
	if err := s.repl.Replicate(replicated.Command{Type: replicated.CmdRequestDeliver, Key: jr.PollHash}); err != nil {
		return nil, err
	}
	return &JoinPoll{Status: models.JoinRequestApproved, Result: &JoinResult{Node: &node, AgentToken: jr.AgentToken}}, nil
}

// uniqueToExists turns a duplicate-name failure into ErrAlreadyExists.
func uniqueToExists(err error) error {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unique") {
		return errors.Wrap(ErrAlreadyExists, "a node with that name already exists")
	}
	return err
}
