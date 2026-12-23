package services

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// Replicator carries a change to a shared record through the fleet, so every
// serving node ends up with it. It returns once this node has applied the
// change. When a service has no Replicator it writes to its own database
// directly, which is how a single node runs.
type Replicator interface {
	Replicate(cmd replicated.Command) error
}

// replication is embedded by the services that write shared records.
type replication struct{ repl Replicator }

// SetReplicator makes the service write shared records through r.
func (r *replication) SetReplicator(x Replicator) { r.repl = x }

// ReplicateTimeout bounds how long a replicated write may take.
const ReplicateTimeout = 10 * time.Second

// putSetting stores a shared setting, replicated when r is set.
func putSetting(db *gorm.DB, r Replicator, key, value string) error {
	if r != nil {
		return r.Replicate(replicated.Command{Type: replicated.CmdSetSetting, Key: key, Value: value})
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&models.Setting{Key: key, Value: value}).Error
}

// deleteSettings removes shared settings, replicated when r is set.
func deleteSettings(db *gorm.DB, r Replicator, keys ...string) error {
	for _, k := range keys {
		if r != nil {
			if err := r.Replicate(replicated.Command{Type: replicated.CmdDeleteSetting, Key: k}); err != nil {
				return err
			}
			continue
		}
		if err := db.Where("key = ?", k).Delete(&models.Setting{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// consumeSetting deletes a shared setting and reports ErrNotFound if it was
// already gone. Of several callers racing for the same setting, exactly one
// gets nil, on this node and across the fleet.
func consumeSetting(db *gorm.DB, r Replicator, key string) error {
	if r != nil {
		err := r.Replicate(replicated.Command{Type: replicated.CmdConsumeSetting, Key: key})
		if errors.Is(err, replicated.ErrSettingGone) {
			return ErrNotFound
		}
		return err
	}
	res := db.Where("key = ?", key).Delete(&models.Setting{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RaftReplicator sends commands through the node's Raft group.
type RaftReplicator struct{ Node *replicated.Node }

// Replicate applies cmd through the group and waits for this node to apply it.
func (r RaftReplicator) Replicate(cmd replicated.Command) error {
	if cmd.Now.IsZero() {
		cmd.Now = time.Now().UTC()
	}
	return r.Node.ApplyOrForward(cmd, ReplicateTimeout)
}
