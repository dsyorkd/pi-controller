package replicated

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// SettingsStore keeps the shared settings in a node's SQLite database.
type SettingsStore struct{ DB *gorm.DB }

// ErrClaimed is the answer to setting.claim when another owner holds a live lease.
var ErrClaimed = errors.New("another node holds this claim")

// ClaimValue builds the value of a claim: who holds it and until when.
func ClaimValue(owner string, until time.Time) string {
	return owner + "|" + until.UTC().Format(time.RFC3339)
}

func parseClaim(v string) (owner string, until time.Time, ok bool) {
	i := strings.LastIndex(v, "|")
	if i < 0 {
		return "", time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v[i+1:])
	if err != nil {
		return "", time.Time{}, false
	}
	return v[:i], t, true
}

// ErrSettingGone is the answer to setting.consume when the setting is not there.
var ErrSettingGone = errors.New("setting is already gone")

// Apply runs one command.
func (s SettingsStore) Apply(cmd Command) error {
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
	if err := s.DB.Order("key").Find(&all).Error; err != nil {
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
		if err := tx.Where("1 = 1").Delete(&models.Setting{}).Error; err != nil {
			return err
		}
		if len(all) == 0 {
			return nil
		}
		return tx.Create(&all).Error
	})
}

func (s SettingsStore) claim(cmd Command) error {
	owner, _, ok := parseClaim(cmd.Value)
	if cmd.Key == "" || !ok || owner == "" || cmd.Now.IsZero() {
		return fmt.Errorf("setting.claim needs a key, an owner and deadline, and a time")
	}
	var cur models.Setting
	err := s.DB.Where("key = ?", cmd.Key).First(&cur).Error
	if err == nil {
		if o, t, ok := parseClaim(cur.Value); ok && o != owner && t.After(cmd.Now) {
			return ErrClaimed
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return s.DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&models.Setting{Key: cmd.Key, Value: cmd.Value}).Error
}
