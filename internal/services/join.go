package services

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	joinTokenPrefix = "pij_"
	// DefaultJoinTokenTTL is used when a caller does not choose a lifetime.
	DefaultJoinTokenTTL = time.Hour
	// MaxJoinTokenTTL caps how long a join token can stay valid.
	MaxJoinTokenTTL = 24 * time.Hour
)

var nodeNamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,63}$`)

// JoinService issues join tokens and enrolls nodes with them.
type JoinService struct {
	events
	replication
	db   *storage.Database
	log  logger.Interface
	pins *AgentPins
}

// NewJoinService creates a JoinService.
func NewJoinService(db *storage.Database, log logger.Interface) *JoinService {
	return &JoinService{db: db, log: log.WithField("service", "join")}
}

// JoinRequest describes the node that is enrolling.
type JoinRequest struct {
	Token         string
	Name          string
	IPAddress     string
	MACAddress    string
	Architecture  string
	Model         string
	SerialNumber  string
	CPUCores      int
	Memory        int64
	OSVersion     string
	KernelVersion string
	// AgentCertFingerprint is the SHA-256 of the agent's TLS certificate (optional).
	AgentCertFingerprint string
	// Replace confirms that a node with the same MAC address should be taken over.
	Replace bool
	// ReplaceByName lets a replacement with a new MAC address take over the live node that has this name. Only an
	// admin approving a join request sets it, after seeing which node it is (the MAC address stays the proof for
	// tokens, so a token can never take over a node by name).
	ReplaceByName bool
	// self marks the controller registering its own machine.
	self bool
}

// JoinResult is returned to a node that has enrolled. AgentToken is the secret
// the control plane will present to the node's agent.
type JoinResult struct {
	Node       *models.Node
	AgentToken string
	// PinCleared is true when the node was replaced by a machine that offered no
	// agent certificate, so the old certificate pin was removed.
	PinCleared bool
}

func randomToken(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateToken issues a single-use join token. The plaintext is returned once
// and cannot be recovered later.
func (s *JoinService) CreateToken(description string, ttl time.Duration) (string, *models.JoinToken, error) {
	return s.CreateTokenFor(description, ttl, false)
}

// CreateTokenFor is CreateToken with a say over whether the node that uses the
// token may take over a node it shares a MAC address with (a re-flashed Pi).
func (s *JoinService) CreateTokenFor(description string, ttl time.Duration, allowReplace bool) (string, *models.JoinToken, error) {
	if ttl <= 0 {
		ttl = DefaultJoinTokenTTL
	}
	if ttl > MaxJoinTokenTTL {
		return "", nil, errors.Wrapf(ErrInvalidInput, "ttl must be at most %s", MaxJoinTokenTTL)
	}
	plain, err := randomToken(joinTokenPrefix)
	if err != nil {
		return "", nil, err
	}
	jt := &models.JoinToken{
		TokenHash:    hashToken(plain),
		Description:  description,
		ExpiresAt:    time.Now().Add(ttl),
		AllowReplace: allowReplace,
	}
	if s.repl != nil {
		jt, err = s.createTokenReplicated(jt)
		return plain, jt, err
	}
	if err := s.db.DB().Create(jt).Error; err != nil {
		return "", nil, errors.Wrap(err, "failed to create join token")
	}
	return plain, jt, nil
}

// Join consumes a join token and registers (or re-registers) the node. A node
// is matched by MAC address, so re-joining after a re-flash keeps its identity
// and rotates its agent token.
func (s *JoinService) Join(req JoinRequest) (*JoinResult, error) {
	if !strings.HasPrefix(req.Token, joinTokenPrefix) {
		return nil, ErrUnauthorized
	}
	if err := validateJoinFields(&req); err != nil {
		return nil, err
	}

	agentToken, err := randomToken("")
	if err != nil {
		return nil, err
	}

	var result *JoinResult
	isNew := false
	if s.repl != nil {
		result, isNew, err = s.joinReplicated(req, agentToken)
		if err != nil {
			return nil, err
		}
		return s.finishJoin(result, isNew, req.AgentCertFingerprint)
	}
	err = s.db.DB().Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		allow, live := liveToken(tx, req.Token)
		if !live {
			return ErrUnauthorized
		}
		req.Replace = allow
		// Atomically consume the token: only one concurrent caller can win.
		res := tx.Model(&models.JoinToken{}).
			Where("token_hash = ? AND used_at IS NULL AND expires_at > ?", hashToken(req.Token), now).
			Update("used_at", now)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrUnauthorized
		}

		node, created, err := upsertNode(tx, req, agentToken)
		if err != nil {
			return err
		}
		isNew = created
		if err := tx.Model(&models.JoinToken{}).Where("token_hash = ?", hashToken(req.Token)).Update("node_id", node.ID).Error; err != nil {
			return err
		}
		result = &JoinResult{Node: node, AgentToken: agentToken}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.finishJoin(result, isNew, req.AgentCertFingerprint)
}

// finishJoin logs and announces a node that has joined.
func (s *JoinService) finishJoin(result *JoinResult, isNew bool, fingerprint string) (*JoinResult, error) {
	cleared, err := s.recordPin(result.Node.ID, fingerprint, !isNew)
	if err != nil {
		return nil, err
	}
	result.PinCleared = cleared
	s.log.WithFields(map[string]interface{}{"node_id": result.Node.ID, "node": result.Node.Name}).Info("Node joined")
	if isNew {
		s.publish(TopicNodes, EventNodeCreated, result.Node)
	} else {
		s.publish(TopicNodes, EventNodeUpdated, result.Node)
	}
	return result, nil
}

// upsertNode registers the node, or re-registers it when its MAC address is
// already known, and stores its new agent token.
func upsertNode(tx *gorm.DB, req JoinRequest, agentToken string) (*models.Node, bool, error) {
	node, isNew, _, err := upsertNodeWas(tx, req, agentToken)
	return node, isNew, err
}

// upsertNodeWas is upsertNode that also says which MAC address a taken-over node had, when the takeover was by name.
func upsertNodeWas(tx *gorm.DB, req JoinRequest, agentToken string) (*models.Node, bool, string, error) {
	// Removing a node only marks its row deleted, and the row still holds
	// the unique name and MAC address. Purge it so the machine, or a
	// replacement with the same name, can join again.
	if err := tx.Unscoped().
		Where("deleted_at IS NOT NULL AND (mac_address = ? OR name = ?)", req.MACAddress, req.Name).
		Delete(&models.Node{}).Error; err != nil {
		return nil, false, "", err
	}

	existing, err := registeredNode(tx, req.MACAddress)
	if err != nil {
		return nil, false, "", err
	}
	if err := checkReplace(existing, req.Replace, req.self); err != nil {
		return nil, false, "", err
	}

	var node models.Node
	isNew := false
	oldMAC := ""
	named, err := takeoverByName(tx, req, existing)
	if err != nil {
		return nil, false, "", err
	}
	lookup := tx.Where("mac_address = ?", req.MACAddress).First(&node)
	switch {
	case named != nil:
		// The same node with another network card: keep its record (and with it its cluster and role), change its MAC.
		node, oldMAC = *named, named.MACAddress
		node.MACAddress = req.MACAddress
	case lookup.Error == nil:
	case errors.Is(lookup.Error, gorm.ErrRecordNotFound):
		if err := checkNameFree(tx, req.Name); err != nil {
			return nil, false, "", err
		}
		node = models.Node{MACAddress: req.MACAddress, Status: models.NodeStatusDiscovered, Role: models.NodeRoleWorker}
		isNew = true
	default:
		return nil, false, "", lookup.Error
	}
	node.Name = req.Name
	node.IPAddress = req.IPAddress
	node.Architecture = req.Architecture
	node.Model = req.Model
	node.SerialNumber = req.SerialNumber
	node.CPUCores = req.CPUCores
	node.Memory = req.Memory
	if req.OSVersion != "" {
		node.OSVersion = req.OSVersion
	}
	if req.KernelVersion != "" {
		node.KernelVersion = req.KernelVersion
	}
	node.AgentToken = agentToken
	if !isNew && req.Replace && !req.self {
		node.TLSOnly = true // in the same write as the replacement
	}
	node.LastSeen = time.Now()
	if err := tx.Save(&node).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, false, "", errors.Wrap(ErrAlreadyExists, "a node with that name already exists")
		}
		return nil, false, "", err
	}
	return &node, isNew, oldMAC, nil
}

// RegisterLocal registers the machine running the API as a node, without a
// join token (it is this very process). It is matched by MAC address like any
// other node and gets a fresh agent token, which the caller hands to its own
// in-process agent.
func (s *JoinService) RegisterLocal(req JoinRequest) (*JoinResult, error) {
	if err := validateJoinFields(&req); err != nil {
		return nil, err
	}
	req.self = true
	agentToken, err := randomToken("")
	if err != nil {
		return nil, err
	}
	if s.repl != nil {
		node, _, err := s.replicateIdentity(req, agentToken)
		if err != nil {
			return nil, err
		}
		s.log.WithFields(map[string]interface{}{"node_id": node.ID, "node": node.Name}).Info("Local node registered")
		return &JoinResult{Node: node, AgentToken: agentToken}, nil
	}
	var result *JoinResult
	err = s.db.DB().Transaction(func(tx *gorm.DB) error {
		node, _, err := upsertNode(tx, req, agentToken)
		if err != nil {
			return err
		}
		result = &JoinResult{Node: node, AgentToken: agentToken}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log.WithFields(map[string]interface{}{"node_id": result.Node.ID, "node": result.Node.Name}).Info("Local node registered")
	return result, nil
}

// InvalidateUnusedTokens deletes every join token nobody has used yet and says how many there were. A stolen-key
// replacement of the CA root calls it, because whoever took the key may have read a token that was never used.
func (s *JoinService) InvalidateUnusedTokens() (int, error) {
	if s.repl != nil {
		return 0, fmt.Errorf("join tokens are shared across a fleet here: invalidating them is not built for that case")
	}
	res := s.db.DB().Where("used_at IS NULL").Delete(&models.JoinToken{})
	if res.Error != nil {
		return 0, errors.Wrap(res.Error, "failed to invalidate join tokens")
	}
	return int(res.RowsAffected), nil
}
