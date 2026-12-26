package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
)

// ErrTokenUnavailable is the answer to token.use when the token is unknown,
// already used or expired. Because every node applies the same log in the same
// order, exactly one of two racing uses of a token wins, on every node.
var ErrTokenUnavailable = errors.New("join token is unknown, used or expired")

// ErrRequestNotPending is the answer to approving or denying a join request
// that is not waiting.
var ErrRequestNotPending = errors.New("join request is not pending")

// joinRequestKeep is how long an expired join request is kept before purging.
const joinRequestKeep = 24 * time.Hour

// TokenRecord is a join token, keyed by the hash of the secret.
type TokenRecord struct {
	Hash        string     `json:"hash"`
	Description string     `json:"description,omitempty"`
	ExpiresAt   time.Time  `json:"expires_at"`
	UsedAt      *time.Time `json:"used_at,omitempty"`
	// NodeMAC is the node that used the token.
	NodeMAC string `json:"node_mac,omitempty"`
	// AllowReplace lets the token take over a node with a known MAC address.
	AllowReplace bool `json:"allow_replace,omitempty"`
}

// RequestRecord is a join request, keyed by the hash of its poll token.
type RequestRecord struct {
	PollHash     string    `json:"poll_hash"`
	Code         string    `json:"code,omitempty"`
	Status       string    `json:"status,omitempty"`
	Name         string    `json:"name,omitempty"`
	IPAddress    string    `json:"ip_address,omitempty"`
	MACAddress   string    `json:"mac_address,omitempty"`
	Architecture string    `json:"architecture,omitempty"`
	Model        string    `json:"model,omitempty"`
	SerialNumber string    `json:"serial_number,omitempty"`
	CPUCores     int       `json:"cpu_cores,omitempty"`
	Memory       int64     `json:"memory,omitempty"`
	RemoteAddr   string    `json:"remote_addr,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	// NodeMAC and AgentToken are set when an admin approves.
	NodeMAC    string `json:"node_mac,omitempty"`
	AgentToken string `json:"agent_token,omitempty"`
	Delivered  bool   `json:"delivered,omitempty"`
	// AgentCertFingerprint is the SHA-256 of the node agent's TLS certificate.
	AgentCertFingerprint string `json:"agent_cert_fingerprint,omitempty"`
}

// JoinStore keeps replicated join tokens and join requests.
type JoinStore struct{ DB *gorm.DB }

// Apply runs one token or request command.
func (s JoinStore) Apply(cmd Command) error {
	switch cmd.Type {
	case CmdTokenCreate:
		if cmd.Token == nil || cmd.Token.Hash == "" || cmd.Token.ExpiresAt.IsZero() {
			return errors.New("token.create needs a hash and an expiry")
		}
		return s.createToken(*cmd.Token)
	case CmdTokenUse:
		if cmd.Key == "" || cmd.Now.IsZero() {
			return errors.New("token.use needs the token hash and the time")
		}
		return s.useToken(cmd.Key, cmd.Now, cmd.Token, cmd.Node)
	case CmdRequestCreate:
		if cmd.Request == nil || cmd.Request.PollHash == "" || cmd.Request.MACAddress == "" {
			return errors.New("request.create needs a poll hash and a MAC address")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error { return createRequest(tx, *cmd.Request) })
	case CmdRequestApprove:
		if cmd.Request == nil || cmd.Request.PollHash == "" || cmd.Request.AgentToken == "" {
			return errors.New("request.approve needs a poll hash and an agent token")
		}
		return s.approveRequest(*cmd.Request, cmd.Node)
	case CmdRequestDeny:
		return s.setRequestStatus(cmd.Key, models.JoinRequestDenied)
	case CmdRequestDeliver:
		return s.DB.Model(&models.JoinRequest{}).Where("poll_hash = ?", cmd.Key).
			Updates(map[string]interface{}{"delivered": true, "agent_token": ""}).Error
	case CmdRequestPurge:
		if cmd.Now.IsZero() {
			return errors.New("request.purge needs the time")
		}
		return s.DB.Where("expires_at < ?", cmd.Now.Add(-joinRequestKeep)).Delete(&models.JoinRequest{}).Error
	default:
		return fmt.Errorf("unknown join command %q", cmd.Type)
	}
}

func (s JoinStore) createToken(t TokenRecord) error {
	var existing models.JoinToken
	err := s.DB.Where("token_hash = ?", t.Hash).First(&existing).Error
	switch {
	case err == nil:
		return nil // applied twice: same as once
	case errors.Is(err, gorm.ErrRecordNotFound):
		return s.DB.Create(&models.JoinToken{TokenHash: t.Hash, Description: t.Description, ExpiresAt: t.ExpiresAt, AllowReplace: t.AllowReplace}).Error
	default:
		return err
	}
}

// useToken spends a token. With a node, the node is stored in the same step: if
// it cannot be stored (a name already taken, a known machine without the right to
// replace it) nothing changes, so the token is not burnt by a join that failed.
func (s JoinStore) useToken(hash string, now time.Time, by *TokenRecord, node *NodeIdentity) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		var t models.JoinToken
		if err := tx.Where("token_hash = ?", hash).First(&t).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTokenUnavailable
			}
			return err
		}
		if t.UsedAt != nil || !now.Before(t.ExpiresAt) {
			return ErrTokenUnavailable
		}
		updates := map[string]interface{}{"used_at": now}
		mac := ""
		if by != nil {
			mac = by.NodeMAC
		}
		if node != nil {
			if err := upsertIdentity(tx, *node); err != nil {
				return err
			}
			mac = node.MACAddress
		}
		if mac != "" {
			var n models.Node
			if err := tx.Select("id").Where(whereMAC, models.CanonicalMAC(mac)).First(&n).Error; err == nil {
				updates["node_id"] = n.ID
			}
		}
		return tx.Model(&models.JoinToken{}).Where("id = ?", t.ID).Updates(updates).Error
	})
}

func createRequest(tx *gorm.DB, r RequestRecord) error {
	// A retry from the same address replaces the earlier request. A request
	// from anywhere else leaves it alone, so knowing a machine's MAC address is
	// not enough to push its real request out of the queue.
	if err := tx.Where("mac_address = ? AND status = ? AND remote_addr = ?", r.MACAddress, models.JoinRequestPending, r.RemoteAddr).Delete(&models.JoinRequest{}).Error; err != nil {
		return err
	}
	status := r.Status
	if status == "" {
		status = models.JoinRequestPending
	}
	return tx.Create(&models.JoinRequest{
		PollHash: r.PollHash, Code: r.Code, Status: status, Name: r.Name, IPAddress: r.IPAddress,
		MACAddress: r.MACAddress, Architecture: r.Architecture, Model: r.Model, SerialNumber: r.SerialNumber,
		CPUCores: r.CPUCores, Memory: r.Memory, RemoteAddr: r.RemoteAddr, ExpiresAt: r.ExpiresAt,
		AgentCertFingerprint: r.AgentCertFingerprint,
	}).Error
}

// approveRequest approves a waiting request. With a node, the node is stored in
// the same step, and only if the request is still waiting: a request that was
// denied meanwhile, or a node that cannot be stored, leaves nothing behind.
func (s JoinStore) approveRequest(r RequestRecord, node *NodeIdentity) error {
	unwrapRequest(&r)
	return s.DB.Transaction(func(tx *gorm.DB) error {
		updates := map[string]interface{}{"status": models.JoinRequestApproved, "agent_token": r.AgentToken}
		if node != nil {
			var waiting int64
			if err := tx.Model(&models.JoinRequest{}).Where("poll_hash = ? AND status = ?", r.PollHash, models.JoinRequestPending).Count(&waiting).Error; err != nil {
				return err
			}
			if waiting != 1 {
				return ErrRequestNotPending
			}
			if err := upsertIdentity(tx, *node); err != nil {
				return err
			}
			r.NodeMAC = node.MACAddress
		}
		if r.NodeMAC != "" {
			var n models.Node
			if err := tx.Select("id").Where(whereMAC, models.CanonicalMAC(r.NodeMAC)).First(&n).Error; err == nil {
				updates["node_id"] = n.ID
			}
		}
		var waiting models.JoinRequest
		if err := tx.Select("id").Where("poll_hash = ? AND status = ?", r.PollHash, models.JoinRequestPending).First(&waiting).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRequestNotPending
			}
			return err
		}
		if err := models.SealColumns("join_requests", waiting.ID, updates, "agent_token"); err != nil {
			return err
		}
		res := tx.Model(&models.JoinRequest{}).
			Where("poll_hash = ? AND status = ?", r.PollHash, models.JoinRequestPending).Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrRequestNotPending
		}
		return nil
	})
}

func (s JoinStore) setRequestStatus(pollHash, status string) error {
	if pollHash == "" {
		return errors.New("the request's poll hash is required")
	}
	res := s.DB.Model(&models.JoinRequest{}).Where("poll_hash = ? AND status = ?", pollHash, models.JoinRequestPending).Update("status", status)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrRequestNotPending
	}
	return nil
}

type joinSnapshot struct {
	Tokens   []TokenRecord   `json:"tokens"`
	Requests []RequestRecord `json:"requests"`
}

// Snapshot returns every token and request, with the nodes they mention named
// by MAC address. The models hide secrets' hashes from JSON, so the snapshot
// uses its own records.
func (s JoinStore) Snapshot() ([]byte, error) {
	var nodes []models.Node
	if err := s.DB.Select("id", "mac_address").Find(&nodes).Error; err != nil {
		return nil, err
	}
	macByID := map[uint]string{}
	for _, n := range nodes {
		macByID[n.ID] = n.MACAddress
	}
	mac := func(id *uint) string {
		if id == nil {
			return ""
		}
		return macByID[*id]
	}

	var tokens []models.JoinToken
	if err := s.DB.Order("token_hash").Find(&tokens).Error; err != nil {
		return nil, err
	}
	var requests []models.JoinRequest
	if err := s.DB.Order("poll_hash").Find(&requests).Error; err != nil {
		return nil, err
	}
	snap := joinSnapshot{Tokens: []TokenRecord{}, Requests: []RequestRecord{}}
	for _, t := range tokens {
		snap.Tokens = append(snap.Tokens, TokenRecord{Hash: t.TokenHash, Description: t.Description, ExpiresAt: t.ExpiresAt, UsedAt: t.UsedAt, NodeMAC: mac(t.NodeID), AllowReplace: t.AllowReplace})
	}
	for _, r := range requests {
		token, err := recordSecret(s.DB, secretRef{"join_requests", "agent_token", sealed.KindJoin, r.PollHash, r.ID, r.SecretUnreadable}, r.AgentToken)
		if err != nil {
			return nil, err
		}
		snap.Requests = append(snap.Requests, RequestRecord{
			PollHash: r.PollHash, Code: r.Code, Status: r.Status, Name: r.Name, IPAddress: r.IPAddress,
			MACAddress: r.MACAddress, Architecture: r.Architecture, Model: r.Model, SerialNumber: r.SerialNumber,
			CPUCores: r.CPUCores, Memory: r.Memory, RemoteAddr: r.RemoteAddr, ExpiresAt: r.ExpiresAt,
			NodeMAC: mac(r.NodeID), AgentToken: token, Delivered: r.Delivered,
			AgentCertFingerprint: r.AgentCertFingerprint,
		})
	}
	return json.Marshal(snap)
}

// Restore replaces every token and request with the snapshot's.
func (s JoinStore) Restore(data []byte) error {
	var snap joinSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		localID := func(mac string) *uint {
			if mac == "" {
				return nil
			}
			var n models.Node
			if err := tx.Select("id").Where(whereMAC, mac).First(&n).Error; err != nil {
				return nil
			}
			return &n.ID
		}
		if err := tx.Where("1 = 1").Delete(&models.JoinToken{}).Error; err != nil {
			return err
		}
		if err := tx.Where("1 = 1").Delete(&models.JoinRequest{}).Error; err != nil {
			return err
		}
		for _, t := range snap.Tokens {
			if err := tx.Create(&models.JoinToken{
				TokenHash: t.Hash, Description: t.Description, ExpiresAt: t.ExpiresAt, UsedAt: t.UsedAt, NodeID: localID(t.NodeMAC), AllowReplace: t.AllowReplace,
			}).Error; err != nil {
				return err
			}
		}
		for _, r := range snap.Requests {
			unwrapRequest(&r)
			if err := tx.Create(&models.JoinRequest{
				PollHash: r.PollHash, Code: r.Code, Status: r.Status, Name: r.Name, IPAddress: r.IPAddress,
				MACAddress: r.MACAddress, Architecture: r.Architecture, Model: r.Model, SerialNumber: r.SerialNumber,
				CPUCores: r.CPUCores, Memory: r.Memory, RemoteAddr: r.RemoteAddr, ExpiresAt: r.ExpiresAt,
				NodeID: localID(r.NodeMAC), AgentToken: r.AgentToken, Delivered: r.Delivered,
				AgentCertFingerprint: r.AgentCertFingerprint,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
