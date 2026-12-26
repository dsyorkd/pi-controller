package models

import (
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"time"

	"gorm.io/gorm"
)

// Join request statuses.
const (
	JoinRequestPending  = "pending"
	JoinRequestApproved = "approved"
	JoinRequestDenied   = "denied"
)

// JoinRequest is a node asking to join without a token: an admin looks at it
// and approves or denies it. The node proves it is the one that asked with a
// poll token whose hash is stored here, and tells the admin apart from other
// requests with the short Code it shows on its own screen.
type JoinRequest struct {
	ID           uint   `json:"id" gorm:"primarykey"`
	PollHash     string `json:"-" gorm:"uniqueIndex;not null"`
	Code         string `json:"code" gorm:"not null"`
	Status       string `json:"status" gorm:"not null;default:pending"`
	Name         string `json:"name" gorm:"not null"`
	IPAddress    string `json:"ip_address"`
	MACAddress   string `json:"mac_address" gorm:"not null"`
	Architecture string `json:"architecture"`
	Model        string `json:"model"`
	SerialNumber string `json:"serial_number"`
	CPUCores     int    `json:"cpu_cores"`
	Memory       int64  `json:"memory"`
	// RemoteAddr is where the request really came from, as the control plane saw it.
	RemoteAddr string    `json:"remote_addr"`
	ExpiresAt  time.Time `json:"expires_at" gorm:"not null"`
	NodeID     *uint     `json:"node_id,omitempty"`
	// AgentCertFingerprint is the SHA-256 of the agent's TLS certificate, when the node sent one.
	AgentCertFingerprint string `json:"agent_cert_fingerprint,omitempty"`
	// ReplacesNode is set when approving this request would take over a node
	// that is already registered. It is computed, not stored.
	ReplacesNode *ReplacedNode `json:"replaces_node,omitempty" gorm:"-"`
	// AgentToken is held only between approval and the node collecting it.
	AgentToken string `json:"-"`
	sealing    []sealPending
	// SecretUnreadable is set when the held token could not be opened in a list read.
	SecretUnreadable bool      `json:"-" gorm:"-"`
	Delivered        bool      `json:"-" gorm:"not null;default:false"`
	CreatedAt        time.Time `json:"created_at"`
}

// ReplacedNode describes the registered node an approval would take over.
type ReplacedNode struct {
	ID        uint   `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	ClusterID *uint  `json:"cluster_id,omitempty"`
	// FingerprintChanged is true when the node's pinned agent certificate differs
	// from the one the request offers.
	FingerprintChanged bool `json:"fingerprint_changed"`
	// ByName is true when the request has a different MAC address from the node, which it would take over only
	// because it asks for the same name (a new network card, or a clone). MACAddress is then the node's current one.
	ByName     bool   `json:"by_name,omitempty"`
	MACAddress string `json:"mac_address,omitempty"`
}

func (r *JoinRequest) sealCols() []sealCol {
	return []sealCol{{column: "agent_token", name: "AgentToken", field: &r.AgentToken, kind: sealed.KindJoin, key: func() string { return r.PollHash }}}
}

// BeforeSave, AfterSave and AfterFind keep the held agent token sealed in the database.
func (r *JoinRequest) BeforeSave(tx *gorm.DB) error {
	var err error
	r.sealing, err = sealBeforeSave(tx, "join_requests", r.ID, r.sealCols(), r.SecretUnreadable)
	return err
}

// AfterSave puts the plain token back into the model.
func (r *JoinRequest) AfterSave(tx *gorm.DB) error {
	err := sealAfterSave(tx, "join_requests", r.ID, r.sealing)
	r.sealing = nil
	return err
}

// AfterFind opens the sealed token.
func (r *JoinRequest) AfterFind(tx *gorm.DB) error {
	return sealAfterFind(tx, "join_requests", r.ID, r.sealCols(), &r.SecretUnreadable)
}
