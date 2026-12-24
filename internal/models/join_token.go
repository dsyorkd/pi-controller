package models

import "time"

// JoinToken lets one node enroll with the control plane. Only a hash of the
// token is stored; the plaintext is shown once when it is created.
type JoinToken struct {
	ID          uint       `json:"id" gorm:"primarykey"`
	TokenHash   string     `json:"-" gorm:"uniqueIndex;not null"`
	Description string     `json:"description"`
	ExpiresAt   time.Time  `json:"expires_at" gorm:"not null"`
	UsedAt      *time.Time `json:"used_at,omitempty"`
	NodeID      *uint      `json:"node_id,omitempty"`
	// AllowReplace lets the node that uses this token take over the record of a
	// node with the same MAC address. Without it such a join is refused.
	AllowReplace bool      `json:"allow_replace" gorm:"not null;default:false"`
	CreatedAt    time.Time `json:"created_at"`
}
