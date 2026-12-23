package replicated

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// SettingsStore keeps the shared settings in a node's SQLite database.
type SettingsStore struct{ DB *gorm.DB }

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
