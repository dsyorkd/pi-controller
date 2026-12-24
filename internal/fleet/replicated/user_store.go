package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// UserRecord is an account, keyed by username. Last login time is not
// replicated: it changes on every login and means something only locally.
type UserRecord struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	Role         string `json:"role"`
	Disabled     bool   `json:"disabled,omitempty"`
	TokenVersion int    `json:"token_version,omitempty"`
	// CreatedMs is when the account was created, in Unix milliseconds. It names
	// the account across nodes: a deleted and recreated account of the same name
	// has a different one, so a snapshot can tell whether it describes the very
	// account a node already has.
	CreatedMs int64 `json:"created_ms,omitempty"`
}

// UserStore keeps replicated accounts, so a login works on any serving node.
type UserStore struct{ DB *gorm.DB }

// Apply runs one user command.
func (s UserStore) Apply(cmd Command) error {
	switch cmd.Type {
	case CmdUserUpsert:
		if cmd.User == nil || cmd.User.Username == "" || cmd.User.PasswordHash == "" {
			return errors.New("user.upsert needs a username and a password hash")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error {
			r := *cmd.User
			if r.Role != "admin" || r.Disabled {
				if err := keepAnAdmin(tx, r.Username); err != nil {
					return err
				}
			}
			return upsertUser(tx, r, false, cmd.Now)
		})
	case CmdUserDelete:
		if cmd.Key == "" {
			return errors.New("user.delete needs the username")
		}
		return s.DB.Transaction(func(tx *gorm.DB) error {
			if err := keepAnAdmin(tx, cmd.Key); err != nil {
				return err
			}
			return tx.Where("username = ?", cmd.Key).Delete(&models.User{}).Error
		})
	default:
		return fmt.Errorf("unknown user command %q", cmd.Type)
	}
}

// ErrLastAdmin is returned when a change would leave no enabled admin.
var ErrLastAdmin = errors.New("this would leave no enabled admin")

// keepAnAdmin refuses to demote, disable or delete the account named, if it is
// an enabled admin and no other enabled admin exists. Every node applies the
// same log in the same order, so two admins removing each other at once cannot
// both succeed.
func keepAnAdmin(tx *gorm.DB, username string) error {
	var u models.User
	if err := tx.Where("username = ?", username).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if u.Role != "admin" || u.Disabled {
		return nil
	}
	var others int64
	if err := tx.Model(&models.User{}).Where("username <> ? AND role = ? AND disabled = ?", username, "admin", false).Count(&others).Error; err != nil {
		return err
	}
	if others == 0 {
		return ErrLastAdmin
	}
	return nil
}

// upsertUser writes an account. From the log the token version never goes down,
// so a replayed record cannot revive revoked sessions. A snapshot is
// authoritative: it sets the version exactly when it describes a different
// account than the one stored (new, recreated, or of unknown identity), because
// versions of different accounts are unrelated. When it describes the very same
// account, an older snapshot must not lower the version either, or restoring it
// would bring revoked sessions back.
func upsertUser(tx *gorm.DB, r UserRecord, authoritative bool, now time.Time) error {
	if err := tx.Unscoped().Where("deleted_at IS NOT NULL AND username = ?", r.Username).Delete(&models.User{}).Error; err != nil {
		return err
	}
	var u models.User
	err := tx.Where("username = ?", r.Username).First(&u).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	exists := err == nil
	sameAccount := exists && r.CreatedMs != 0 && u.CreatedAt.UnixMilli() == r.CreatedMs
	u.Username, u.PasswordHash, u.Role, u.Disabled = r.Username, r.PasswordHash, r.Role, r.Disabled
	if !exists {
		// The creation time is part of the record (or of the log entry), so it
		// is the same on every node.
		switch {
		case r.CreatedMs != 0:
			u.CreatedAt = time.UnixMilli(r.CreatedMs).UTC()
		case !now.IsZero():
			u.CreatedAt = now.Truncate(time.Millisecond)
		}
	}
	// An account that existed before replication has a creation time of its own
	// on each node. Once a record names the account's creation time, every node
	// adopts it, so from then on all of them agree on which account a snapshot
	// describes and an older snapshot cannot lower its version.
	if exists && r.CreatedMs != 0 && !sameAccount {
		u.CreatedAt = time.UnixMilli(r.CreatedMs).UTC()
	}
	// A replayed or older record must not bring revoked sessions back to life.
	if (authoritative && !sameAccount) || r.TokenVersion > u.TokenVersion {
		u.TokenVersion = r.TokenVersion
	}
	if u.Role == "" {
		u.Role = "viewer"
	}
	return tx.Save(&u).Error
}

// Snapshot returns every account.
func (s UserStore) Snapshot() ([]byte, error) {
	var users []models.User
	if err := s.DB.Order("username").Find(&users).Error; err != nil {
		return nil, err
	}
	out := make([]UserRecord, 0, len(users))
	for _, u := range users {
		out = append(out, UserRecord{Username: u.Username, PasswordHash: u.PasswordHash, Role: u.Role, Disabled: u.Disabled, TokenVersion: u.TokenVersion, CreatedMs: u.CreatedAt.UnixMilli()})
	}
	return json.Marshal(out)
}

// Restore makes this node's accounts match the snapshot.
func (s UserStore) Restore(data []byte) error {
	var want []UserRecord
	if err := json.Unmarshal(data, &want); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		names := make([]string, 0, len(want))
		for _, u := range want {
			names = append(names, u.Username)
		}
		q := tx.Where("1 = 1")
		if len(names) > 0 {
			q = tx.Where("username NOT IN ?", names)
		}
		if err := q.Delete(&models.User{}).Error; err != nil {
			return err
		}
		for _, u := range want {
			if err := upsertUser(tx, u, true, time.Time{}); err != nil {
				return err
			}
		}
		return nil
	})
}
