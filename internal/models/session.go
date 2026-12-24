package models

import "time"

// Session is one sign-in of one account on one device. The refresh token that belongs to it changes on every use
// (rotation); using an old one again, after the short overlap, means it was copied, and ends the session.
// Sessions live on the node that issued them and are not replicated (see internal/services/auth_sessions.go).
type Session struct {
	// ID is random and unguessable; tokens carry it.
	ID       string `json:"id" gorm:"primarykey"`
	Username string `json:"username" gorm:"index;not null"`
	// CurrentJTI is the identifier of the newest refresh token. PrevJTI is the one before it, still accepted until
	// PrevUntil so two tabs that refresh at the same moment do not end the session.
	CurrentJTI string     `json:"-" gorm:"not null"`
	PrevJTI    string     `json:"-"`
	PrevUntil  *time.Time `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt time.Time  `json:"last_used_at"`
	ExpiresAt  time.Time  `json:"expires_at" gorm:"not null"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}
