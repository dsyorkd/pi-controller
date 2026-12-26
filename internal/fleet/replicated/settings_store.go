package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
)

// SettingsStore keeps the shared settings in a node's SQLite database.
type SettingsStore struct{ DB *gorm.DB }

// ErrClaimed is the answer to setting.claim when another owner holds a live lease.
var ErrClaimed = errors.New("another node holds this claim")

// ClaimValue builds the value of a claim: who holds it, for how long without a
// renewal, and a number that changes on every renewal so others can see it did.
func ClaimValue(owner string, ttl time.Duration, nonce string) string {
	return owner + "|" + strconv.FormatInt(ttl.Milliseconds(), 10) + "|" + nonce
}

func parseClaim(v string) (owner string, ttl time.Duration, ok bool) {
	parts := strings.Split(v, "|")
	if len(parts) < 3 {
		return "", 0, false
	}
	ms, err := strconv.ParseInt(parts[len(parts)-2], 10, 64)
	if err != nil || ms < 0 {
		return "", 0, false
	}
	return strings.Join(parts[:len(parts)-2], "|"), time.Duration(ms) * time.Millisecond, true
}

// Setting reads one shared setting.
func (s SettingsStore) Setting(key string) (string, bool, error) {
	var cur models.Setting
	err := s.DB.Where("key = ?", key).First(&cur).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	return cur.Value, err == nil, err
}

// ErrSettingGone is the answer to setting.consume when the setting is not there.
var ErrSettingGone = errors.New("setting is already gone")

// ErrMemberSetting is the answer to a command about a setting that belongs to one member (its sealing state).
var ErrMemberSetting = errors.New("this setting belongs to one node and is never shared")

// Apply runs one command.
func (s SettingsStore) Apply(cmd Command) error {
	if sealed.IsMemberSetting(cmd.Key) && cmd.Type != CmdClaimSetting {
		return ErrMemberSetting
	}
	switch cmd.Type {
	case CmdSetSetting:
		if cmd.Key == "" {
			return fmt.Errorf("setting.set needs a key")
		}
		return s.DB.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "key"}},
			DoUpdates: clause.AssignmentColumns([]string{"value"}),
		}).Create(&models.Setting{Key: cmd.Key, Value: cmd.Value}).Error
	case CmdDeleteSetting:
		if cmd.Key == "" {
			return fmt.Errorf("setting.delete needs a key")
		}
		return s.DB.Where("key = ?", cmd.Key).Delete(&models.Setting{}).Error
	case CmdClaimSetting:
		return s.claim(cmd)
	case CmdConsumeSetting:
		if cmd.Key == "" {
			return fmt.Errorf("setting.consume needs a key")
		}
		res := s.DB.Where("key = ?", cmd.Key).Delete(&models.Setting{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrSettingGone
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", cmd.Type)
	}
}

// Snapshot returns every setting.
func (s SettingsStore) Snapshot() ([]byte, error) {
	var all []models.Setting
	if err := s.DB.Where("key NOT IN ?", sealed.MemberSettings).Order("key").Find(&all).Error; err != nil {
		return nil, err
	}
	return json.Marshal(all)
}

// Restore replaces every setting with the snapshot's.
func (s SettingsStore) Restore(data []byte) error {
	var all []models.Setting
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("key NOT IN ?", sealed.MemberSettings).Delete(&models.Setting{}).Error; err != nil {
			return err
		}
		kept := all[:0]
		for _, st := range all {
			if !sealed.IsMemberSetting(st.Key) {
				kept = append(kept, st)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		return tx.Create(&kept).Error
	})
}

// claim is a compare-and-set: it replaces the claim the leader saw (Expect), or
// creates one when the leader saw none.
func (s SettingsStore) claim(cmd Command) error {
	owner, _, ok := parseClaim(cmd.Value)
	if cmd.Key == "" || !ok || owner == "" {
		return fmt.Errorf("setting.claim needs a key and a value of the form owner|ttl|nonce")
	}
	cur, exists, err := s.Setting(cmd.Key)
	if err != nil {
		return err
	}
	switch {
	case cmd.Expect == nil && exists, cmd.Expect != nil && (!exists || cur != *cmd.Expect):
		return ErrClaimed
	}
	return s.DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&models.Setting{Key: cmd.Key, Value: cmd.Value}).Error
}
