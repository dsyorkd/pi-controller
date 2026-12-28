package services

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/models"
)

const (
	joinPollPrefix = "pirp_"
	// JoinRequestTTL is how long a request waits for an admin.
	JoinRequestTTL = 10 * time.Minute
	// MaxPendingJoinRequests caps open requests in total, and MaxPendingPerAddr
	// per source address, so the public endpoint cannot be used to fill the database.
	MaxPendingJoinRequests = 20
	MaxPendingPerAddr      = 3
	// joinRequestKeep is how long finished requests stay before cleanup.
	joinRequestKeep = time.Hour
)

// JoinPoll is what a waiting node learns about its request.
type JoinPoll struct {
	Status string // pending, approved, denied or expired
	// Result is set once, on the first poll after approval.
	Result *JoinResult
	// Collected is true when an approved request's token was already handed out.
	Collected bool
}

// code returns six random digits, grouped for reading aloud: "123 456".
func newJoinCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generate code: %w", err)
	}
	s := fmt.Sprintf("%06d", n.Int64())
	return s[:3] + " " + s[3:], nil
}

// CreateRequest records a node's request to join and returns the secret the
// node polls with, shown once. The request is public, so it is validated and
// capped. remoteAddr is the connection's real source address.
func (s *JoinService) CreateRequest(req JoinRequest, remoteAddr string) (string, *models.JoinRequest, error) {
	if err := validateJoinFields(&req); err != nil {
		return "", nil, err
	}
	poll, err := randomToken(joinPollPrefix)
	if err != nil {
		return "", nil, err
	}
	code, err := newJoinCode()
	if err != nil {
		return "", nil, err
	}

	jr := &models.JoinRequest{
		PollHash: hashToken(poll), Code: code, Status: models.JoinRequestPending,
		Name: req.Name, IPAddress: req.IPAddress, MACAddress: req.MACAddress,
		Architecture: req.Architecture, Model: req.Model, SerialNumber: req.SerialNumber,
		CPUCores: req.CPUCores, Memory: req.Memory,
		RemoteAddr: remoteAddr, ExpiresAt: time.Now().Add(JoinRequestTTL),
		AgentCertFingerprint: req.AgentCertFingerprint,
	}
	if s.repl != nil {
		jr, err = s.createRequestReplicated(jr, remoteAddr)
	} else {
		err = s.db.DB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("expires_at < ?", time.Now().Add(-joinRequestKeep)).Delete(&models.JoinRequest{}).Error; err != nil {
				return err
			}
			if err := checkRequestCaps(tx, remoteAddr); err != nil {
				return err
			}
			// A retry from the same address replaces the earlier request; a request
			// from anywhere else does not push it out of the queue.
			if err := tx.Where("mac_address = ? AND status = ? AND remote_addr = ?", req.MACAddress, models.JoinRequestPending, remoteAddr).Delete(&models.JoinRequest{}).Error; err != nil {
				return err
			}
			return tx.Create(jr).Error
		})
	}
	if err != nil {
		return "", nil, err
	}
	s.log.WithFields(map[string]interface{}{"request_id": jr.ID, "node": jr.Name, "remote": remoteAddr}).Info("Join request received")
	return poll, jr, nil
}

// ListRequests returns requests still waiting for a decision, oldest first.
func (s *JoinService) ListRequests() ([]models.JoinRequest, error) {
	var out []models.JoinRequest
	err := s.db.DB().Where("status = ? AND expires_at > ?", models.JoinRequestPending, time.Now()).
		Order("created_at ASC, id ASC").Find(&out).Error
	if err != nil {
		return nil, errors.Wrap(err, "failed to list join requests")
	}
	for i := range out {
		out[i].ReplacesNode = s.replacesNode(s.db.DB(), out[i].MACAddress, out[i].Name, out[i].AgentCertFingerprint)
	}
	return out, nil
}

func (s *JoinService) pendingRequest(tx *gorm.DB, id uint) (*models.JoinRequest, error) {
	var jr models.JoinRequest
	if err := tx.First(&jr, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.Wrapf(ErrNotFound, "join request %d not found", id)
		}
		return nil, err
	}
	if jr.Status != models.JoinRequestPending || !jr.ExpiresAt.After(time.Now()) {
		return nil, errors.Wrap(ErrConflict, "that join request is no longer waiting")
	}
	return &jr, nil
}

// Approve enrolls the node behind a request. The node collects its agent token
// by polling; the token is never returned to the admin.
func (s *JoinService) Approve(id uint) (*models.Node, error) {
	a, err := s.ApproveRequest(id, false)
	if err != nil {
		return nil, err
	}
	return a.Node, nil
}

// Approval is the outcome of approving a join request.
type Approval struct {
	Node *models.Node
	// PinCleared is true when a replaced node's old agent certificate pin was
	// removed because the new machine offered no certificate.
	PinCleared bool
}

// ApproveRequest is Approve with the admin's say on replacing a registered node
// that has the request's MAC address. Without replace such an approval is refused.
func (s *JoinService) ApproveRequest(id uint, replace bool) (*Approval, error) {
	if s.repl != nil {
		return s.approveReplicated(id, replace)
	}
	agentToken, err := randomToken("")
	if err != nil {
		return nil, err
	}
	var node *models.Node
	var fingerprint, oldMAC string
	isNew := false
	err = s.db.DB().Transaction(func(tx *gorm.DB) error {
		jr, err := s.pendingRequest(tx, id)
		if err != nil {
			return err
		}
		fingerprint = jr.AgentCertFingerprint
		node, isNew, oldMAC, err = upsertNodeWas(tx, JoinRequest{
			Name: jr.Name, IPAddress: jr.IPAddress, MACAddress: jr.MACAddress, Architecture: jr.Architecture,
			Model: jr.Model, SerialNumber: jr.SerialNumber, CPUCores: jr.CPUCores, Memory: jr.Memory, Replace: replace,
			ReplaceByName: replace,
		}, agentToken)
		if err != nil {
			return err
		}
		approved := map[string]interface{}{"status": models.JoinRequestApproved, "node_id": node.ID, "agent_token": agentToken}
		if err := models.SealColumns("join_requests", id, approved, "agent_token"); err != nil {
			return err
		}
		res := tx.Model(&models.JoinRequest{}).Where("id = ? AND status = ?", id, models.JoinRequestPending).Updates(approved)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.Wrap(ErrConflict, "that join request is no longer waiting")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.forgetOldMAC(oldMAC); err != nil {
		return nil, err
	}
	cleared, err := s.recordPin(node.ID, fingerprint, !isNew)
	if err != nil {
		return nil, err
	}
	s.log.WithFields(map[string]interface{}{"request_id": id, "node_id": node.ID, "node": node.Name, "replaced": replace && !isNew, "new_mac": oldMAC != ""}).Info("Join request approved")
	if isNew {
		s.publish(TopicNodes, EventNodeCreated, node)
	} else {
		s.publish(TopicNodes, EventNodeUpdated, node)
	}
	return &Approval{Node: node, PinCleared: cleared}, nil
}

// forgetOldMAC drops what was kept for the old MAC address of a node taken over by name (its agent certificate pin).
func (s *JoinService) forgetOldMAC(oldMAC string) error {
	if oldMAC == "" || s.pins == nil {
		return nil
	}
	return s.pins.ForgetMAC(oldMAC)
}

// Deny rejects a request.
func (s *JoinService) Deny(id uint) error {
	if s.repl != nil {
		return s.denyReplicated(id)
	}
	err := s.db.DB().Transaction(func(tx *gorm.DB) error {
		if _, err := s.pendingRequest(tx, id); err != nil {
			return err
		}
		return tx.Model(&models.JoinRequest{}).Where("id = ?", id).Update("status", models.JoinRequestDenied).Error
	})
	if err == nil {
		s.log.WithField("request_id", id).Info("Join request denied")
	}
	return err
}

// Poll tells a node where its request stands. An approved request hands over
// the agent token once; later polls report it as collected.
func (s *JoinService) Poll(pollToken string) (*JoinPoll, error) {
	if s.repl != nil {
		return s.pollReplicated(pollToken)
	}
	var out *JoinPoll
	err := s.db.DB().Transaction(func(tx *gorm.DB) error {
		var jr models.JoinRequest
		if err := tx.Where("poll_hash = ?", hashToken(pollToken)).First(&jr).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrUnauthorized
			}
			return err
		}
		switch {
		case jr.Status == models.JoinRequestDenied:
			out = &JoinPoll{Status: models.JoinRequestDenied}
		case jr.Status == models.JoinRequestPending && !jr.ExpiresAt.After(time.Now()):
			out = &JoinPoll{Status: "expired"}
		case jr.Status == models.JoinRequestPending:
			out = &JoinPoll{Status: models.JoinRequestPending}
		case jr.Delivered || jr.NodeID == nil:
			out = &JoinPoll{Status: models.JoinRequestApproved, Collected: true}
		default:
			var node models.Node
			if err := tx.First(&node, *jr.NodeID).Error; err != nil {
				return err
			}
			// Hand the token over once; the request row keeps no copy afterwards.
			res := tx.Model(&models.JoinRequest{}).Where("id = ? AND delivered = ?", jr.ID, false).
				Updates(map[string]interface{}{"delivered": true, "agent_token": ""})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				out = &JoinPoll{Status: models.JoinRequestApproved, Collected: true}
				return nil
			}
			out = &JoinPoll{Status: models.JoinRequestApproved, Result: &JoinResult{Node: &node, AgentToken: jr.AgentToken}}
		}
		return nil
	})
	return out, err
}

// checkRequestCaps refuses a new request when too many are already waiting,
// in total or from one address.
func checkRequestCaps(tx *gorm.DB, remoteAddr string) error {
	open := tx.Model(&models.JoinRequest{}).Where("status = ? AND expires_at > ?", models.JoinRequestPending, time.Now())
	var total, fromAddr int64
	if err := open.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return err
	}
	if total >= MaxPendingJoinRequests {
		return errors.Wrap(ErrConflict, "too many join requests are waiting; ask an admin to clear them")
	}
	if err := open.Session(&gorm.Session{}).Where("remote_addr = ?", remoteAddr).Count(&fromAddr).Error; err != nil {
		return err
	}
	if fromAddr >= MaxPendingPerAddr {
		return errors.Wrap(ErrConflict, "this address already has join requests waiting")
	}
	return nil
}
