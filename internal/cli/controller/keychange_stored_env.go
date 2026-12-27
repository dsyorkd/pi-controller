package controller

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/fleet/keychange"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// storedBox is the box that seals the database columns on this member.
func storedBox() (*services.SecretBox, error) {
	b, ok := sealed.Installed().(*services.SecretBox)
	if !ok || b == nil {
		return nil, errors.New("sealing is not on in this controller, so there is no stored-secrets key to change")
	}
	return b, nil
}

// storedEnv is keychange.Env for the key that seals stored secrets (secrets.key): the box that seals the columns, the
// files next to the key that keep a change alive across a restart, and this member's own rows.
type storedEnv struct{ keychangeBase }

func newStoredEnv(s *sharedSecrets) storedEnv {
	return storedEnv{keychangeBase{s: s, kind: storedKind}}
}

func (e storedEnv) nextPath() string { return e.s.keyPath + ".next" }
func (e storedEnv) oldPath() string  { return e.s.keyPath + ".old" }

// Blocked says why the key may not be changed now. Every member of the group must be online and have told the fleet
// that it reads sealed:v2 values; a member that reports nothing (an older build) counts as unable, because it would take
// a value sealed under the new key for plain text.
func (e storedEnv) Blocked() (string, error) {
	if e.s.keyPath == "" {
		return "stored secrets are not sealed on this node (no database file), so there is no key to change", nil
	}
	if _, err := storedBox(); err != nil {
		return err.Error(), nil
	}
	if reason, err := e.commonBlocked(); err != nil || reason != "" {
		return reason, err
	}
	return e.readersMissing()
}

// readersMissing names a member that has not reported the v2 reader.
func (e storedEnv) readersMissing() (string, error) {
	ids, err := e.s.node.MemberIDs()
	if err != nil {
		return "", err
	}
	if e.s.sealedVersions == nil || e.s.gossip == nil && len(e.s.sealedVersions()) == 0 {
		return "the fleet's gossip is not running, so it cannot be told which members read the new format", nil
	}
	reported := e.s.sealedVersions()
	var missing []string
	for _, id := range ids {
		if reported[id] < sealed.ReadVersion {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("these members have not reported that they read the new sealed format (offline, or an older build): %s. "+
			"Update them first; a member that cannot read it would take a value sealed under the new key for plain text", strings.Join(missing, ", ")), nil
	}
	return "", nil
}

func (e storedEnv) Accept() error {
	key, err := e.next()
	if err != nil {
		return err
	}
	box, err := storedBox()
	if err != nil {
		return err
	}
	if cur, rerr := os.ReadFile(e.nextPath()); rerr != nil || !bytes.Equal(cur, key) {
		if err := writeFileAtomic(e.nextPath(), key); err != nil {
			return err
		}
	}
	return box.AddOpenKey(key)
}

// Use replaces secrets.key with the new key. The old key is written to secrets.key.old first and the box is told about
// it, so no step loses the ability to open a value: a restart at any point finds both keys.
func (e storedEnv) Use(_ bool) error {
	key, err := e.next()
	if err != nil {
		return err
	}
	box, err := storedBox()
	if err != nil {
		return err
	}
	have, err := os.ReadFile(e.s.keyPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(have, key) {
		if err := writeFileAtomic(e.oldPath(), have); err != nil {
			return err
		}
		if err := box.AddOpenKey(have); err != nil {
			return err
		}
		if err := writeFileAtomic(e.s.keyPath, key); err != nil {
			return err
		}
	}
	return box.UseKey(key)
}

// Reseal writes every value this member holds sealed under another key again under the current one, and the key check.
// It is safe to repeat: values already under the current key are left alone.
func (e storedEnv) Reseal() error {
	box, err := storedBox()
	if err != nil {
		return err
	}
	return resealStored(e.s.db.DB(), box.CurrentKeyID())
}

// resealStored seals again, under the box's current key, every locally sealed value that is not already under it.
func resealStored(db *gorm.DB, curKid string) error {
	cur := sealed.PrefixV2 + curKid + ":"
	return db.Transaction(func(tx *gorm.DB) error {
		if err := rewriteColumns(tx, kindLocal, func(c sealedColumn, id uint, v string) (string, error) {
			if strings.HasPrefix(v, cur) {
				return v, nil
			}
			plain, err := sealed.Open(c.table, c.column, id, v)
			if err != nil {
				return "", err
			}
			return sealed.Seal(c.table, c.column, id, plain)
		}); err != nil {
			return err
		}
		// The check that tells a wrong key from a damaged row is sealed with the key as well.
		var check models.Setting
		err := tx.Where("key = ?", sealCheckKey).Limit(1).Find(&check).Error
		if err != nil || check.Key == "" || strings.HasPrefix(check.Value, cur) {
			return err
		}
		plain, err := sealed.Open("settings", sealCheckKey, 1, check.Value)
		if err != nil {
			return err
		}
		nv, err := sealed.Seal("settings", sealCheckKey, 1, plain)
		if err != nil {
			return err
		}
		return tx.Model(&models.Setting{}).Where("key = ?", sealCheckKey).Update("value", nv).Error
	})
}

// Settle runs when no change is running. A member that switched seals once more (so nothing is left under the old key),
// then drops the old key; a member that only accepted the new key forgets it. The leader also removes a new key that
// was shared but never used.
func (e storedEnv) Settle() error {
	if e.s.keyPath == "" {
		return nil
	}
	if e.IsLeader() {
		if err := e.dropAbandoned(); err != nil {
			return err
		}
	}
	_, nextErr := os.Stat(e.nextPath())
	_, oldErr := os.Stat(e.oldPath())
	if errors.Is(nextErr, os.ErrNotExist) && errors.Is(oldErr, os.ErrNotExist) {
		return nil
	}
	box, err := storedBox()
	if err != nil {
		return err
	}
	if !errors.Is(oldErr, os.ErrNotExist) { // this member switched: nothing may stay under the old key
		if err := e.Reseal(); err != nil {
			return err
		}
	}
	for _, p := range []string{e.oldPath(), e.nextPath()} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	box.DropOpenKeys()
	e.s.log.WithField("setting", settingSharedKey).Info("The change of the key that seals stored secrets is over on this member")
	return nil
}

var _ keychange.Env = storedEnv{}
