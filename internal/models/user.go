package models

import (
	"time"

	"gorm.io/gorm"
)

// User is an account that can authenticate against the control plane API.
type User struct {
	ID           uint   `json:"id" gorm:"primarykey"`
	Username     string `json:"username" gorm:"uniqueIndex;not null"`
	PasswordHash string `json:"-" gorm:"not null"`
	Role         string `json:"role" gorm:"not null;default:'viewer'"`
	Disabled     bool   `json:"disabled" gorm:"not null;default:false"`
	// TokenVersion is bumped to end every session of this user at once (logout,
	// password change, disable, role change). Tokens carry the version they were
	// issued under and are refused once it moves on.
	TokenVersion int            `json:"-" gorm:"not null;default:0"`
	LastLoginAt  *time.Time     `json:"last_login_at,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	DeletedAt    gorm.DeletedAt `json:"-" gorm:"index"`
}
