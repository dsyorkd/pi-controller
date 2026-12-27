package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/sealed"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// sealedColumn is one column that is kept sealed in the database.
type sealedColumn struct{ table, column string }

// sealedColumns are the secrets stored for other machines: agent tokens, K3s join tokens and kubeconfigs.
var sealedColumns = []sealedColumn{
	{"nodes", "agent_token"},
	{"clusters", "node_token"},
	{"clusters", "kube_config"},
	{"join_requests", "agent_token"},
}

const (
	// sealedMarkerKey says that sealing has been on for this database, so a missing key is never a fresh start.
	sealedMarkerKey = sealed.SettingMarker
	// sealCopyPrefix names the database copy taken before the first sealing pass.
	sealCopyPrefix = "pre-seal"
	// sealCopyKeep is how long such a copy is kept: it holds the secrets in plain text.
	sealCopyKeep = 14 * 24 * time.Hour
	// sealCheckKey is a setting that holds a small known value sealed with the key: if it opens, the key is the right one.
	sealCheckKey = sealed.SettingCheck
	// sealCopyPendingKey names the copy taken for a pass that has not finished. While it is set, a start after a
	// failed pass reuses that copy instead of taking another plain-text copy; it is cleared when the pass succeeds,
	// so a later pass (after unseal) always gets a fresh copy of the database as it is then.
	sealCopyPendingKey = sealed.SettingPendingCopy
)

// sealingKeyPath is the key file next to the database, or "" for a database in memory.
func sealingKeyPath(cfg *config.Config) string {
	p := cfg.Database.Path
	if p == "" || p == ":memory:" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "secrets.key")
}

// valueKind says which stored values a query is about.
type valueKind int

const (
	kindPlain    valueKind = iota // text from before sealing
	kindLocal                     // sealed with this controller's key (sealed:v1: or sealed:v2:)
	kindEnvelope                  // an envelope from the replicated log, not yet sealed with the local key (sealed:fleet:)
	kindSealed                    // either of the last two
)

// valueCond is the SQL condition for a non-empty value of the given kind in a column.
func valueCond(column string, k valueKind) string {
	local := fmt.Sprintf("(%s LIKE '%s%%' OR %s LIKE '%s%%')", column, sealed.Prefix, column, sealed.PrefixV2)
	envelope := fmt.Sprintf("%s LIKE '%s%%'", column, sealed.EnvelopePrefix)
	switch k {
	case kindLocal:
		return local
	case kindEnvelope:
		return envelope
	case kindSealed:
		return "(" + local + " OR " + envelope + ")"
	default:
		return fmt.Sprintf("%s <> '' AND NOT %s AND NOT %s", column, local, envelope)
	}
}

// countValues counts the non-empty values of the given kind in the sealed columns.
func countValues(db *gorm.DB, k valueKind) (int, error) {
	total := 0
	for _, c := range sealedColumns {
		var n int64
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s", c.table, valueCond(c.column, k))
		if err := db.Raw(q).Scan(&n).Error; err != nil {
			return 0, err
		}
		total += int(n)
	}
	return total, nil
}

func sealingMarked(db *gorm.DB) (bool, error) {
	var n int64
	err := db.Model(&models.Setting{}).Where("key = ?", sealedMarkerKey).Count(&n).Error
	return n > 0, err
}

// startSealing turns on sealing of stored secrets for this controller. It refuses to start (returns an error) when
// the database holds sealed values and the key is missing or wrong: a new key is never made silently. A first start on
// an older database takes a checked copy, then seals what is stored in plain text. With shared fleet data on, the
// secrets in the replicated records are sealed for the fleet as well (see the sealed package), and a member that has
// not yet taken over the fleet's key waits to seal anything locally until it has (see sealAfterAdoption).
func startSealing(cfg *config.Config, db *storage.Database, log logger.Interface, now time.Time) error {
	keyPath := sealingKeyPath(cfg)
	if keyPath == "" {
		return nil // a database in memory: nothing is kept
	}
	if cfg.Fleet.Replication.Enabled {
		keys, err := checkFleetSecret(cfg.Fleet.SecretFile)
		if err != nil {
			return err
		}
		if err := useRecordKey(keys); err != nil {
			return err
		}
	}
	marked, err := sealingMarked(db.DB())
	if err != nil {
		return fmt.Errorf("check whether secrets are sealed: %w", err)
	}
	have, err := countValues(db.DB(), kindLocal)
	if err != nil {
		return fmt.Errorf("check for sealed secrets: %w", err)
	}
	if cfg.Fleet.Replication.Enabled && !cfg.Fleet.Replication.Bootstrap && !marked && have == 0 {
		// A member that joins gets the fleet's secrets.key, so a key made now would be replaced a moment later and
		// everything sealed with it would stop opening. Records that arrive meanwhile are kept as the fleet's
		// envelopes, which this member can open; they are sealed locally right after the key is taken over.
		log.Info("This node seals stored secrets with the fleet's key once it has taken it over")
		return nil
	}
	sealedBefore := marked || have > 0
	if _, serr := os.Stat(keyPath); errors.Is(serr, os.ErrNotExist) && sealedBefore {
		return fmt.Errorf("the database holds sealed secrets but their key %s is missing, so no new key is made: put the key file back from your backup of it. If it is gone for good, run `pi secrets reset --i-understand`, which keeps every row but blanks the sealed secrets so each node must be enrolled again", keyPath)
	}
	box, err := services.NewSecretBox(keyPath)
	if err != nil {
		return err
	}
	sealed.Use(box)
	if sealedBefore {
		if err := verifySealKey(db.DB(), keyPath); err != nil {
			sealed.Use(nil)
			return err
		}
	}
	if err := sealPlainValues(cfg, db, log, now); err != nil {
		return err
	}
	if err := finishSealing(db.DB(), log, now); err != nil {
		return err
	}
	removeOldCopies(cfg.App.DataDir, now, log)
	return nil
}

// sealPlainValues seals what is stored in plain text, after a checked copy of the database. If the copy cannot be
// made nothing is sealed this time.
func sealPlainValues(cfg *config.Config, db *storage.Database, log logger.Interface, now time.Time) error {
	plain, err := countValues(db.DB(), kindPlain)
	if err != nil {
		return fmt.Errorf("check for secrets stored in plain text: %w", err)
	}
	if plain == 0 {
		return nil
	}
	copyPath, cerr := pendingCopy(db.DB())
	if cerr != nil {
		copyPath, cerr = databaseCopy(db, cfg.App.DataDir, sealCopyPrefix, now)
		if cerr == nil {
			cerr = rememberPendingCopy(db.DB(), copyPath)
		}
	}
	if cerr != nil {
		log.WithError(cerr).Error("Stored secrets are not sealed this time: the database copy that must come first could not be made. They are sealed at the next start once it can")
		return nil
	}
	if err := sealPass(db.DB()); err != nil {
		return fmt.Errorf("seal the stored secrets (the database copy %s is untouched): %w", copyPath, err)
	}
	if err := db.DB().Where("key = ?", sealCopyPendingKey).Delete(&models.Setting{}).Error; err != nil {
		return fmt.Errorf("record that the sealing pass finished: %w", err)
	}
	log.WithField("copy", copyPath).Warn("Stored secrets are now sealed. The database copy taken first holds them in plain text; it is removed after 14 days, or at once with `pi secrets delete-copies`")
	return nil
}

// finishSealing records that sealing is on (the marker and the key check) and seals the values that arrived as the
// fleet's envelopes with the local key.
func finishSealing(db *gorm.DB, log logger.Interface, now time.Time) error {
	marked, err := sealingMarked(db)
	if err != nil {
		return err
	}
	if !marked {
		if err := db.Create(&models.Setting{Key: sealedMarkerKey, Value: now.UTC().Format(time.RFC3339)}).Error; err != nil {
			return fmt.Errorf("record that secrets are sealed: %w", err)
		}
	}
	if err := ensureSealCheck(db); err != nil {
		return err
	}
	converted, left, err := convertEnvelopes(db, true)
	if err != nil {
		return fmt.Errorf("seal the secrets that arrived from the fleet: %w", err)
	}
	if left > 0 {
		log.WithField("count", left).Warn("Some secrets from the fleet cannot be opened by this node yet; they are kept as they are and shown as unreadable")
	}
	if converted > 0 {
		log.WithField("count", converted).Info("Sealed the secrets that arrived from the fleet with this node's own key")
	}
	return nil
}

// sealAfterAdoption turns local sealing on for a member that has just taken over the fleet's secrets.key: it installs
// the key, replaces its key check (the old one belonged to the key that was replaced) and seals what arrived as
// envelopes.
func sealAfterAdoption(db *gorm.DB, keyPath string, log logger.Interface, now time.Time) error {
	box, err := services.NewSecretBox(keyPath)
	if err != nil {
		return err
	}
	sealed.Use(box)
	if _, err := os.Stat(keyPath + services.OldKeySuffix); err == nil {
		// This member held rows under its own key: they open through the kept key and are sealed again under the
		// fleet's, then the kept key is removed. If that fails the file stays and is loaded at the next start.
		if err := resealStored(db, box.CurrentKeyID()); err != nil {
			return fmt.Errorf("seal this member's rows again under the fleet's key (its own key is kept in %s): %w", keyPath+services.OldKeySuffix, err)
		}
		box.DropOpenKeys()
		if err := os.Remove(keyPath + services.OldKeySuffix); err != nil && !os.IsNotExist(err) {
			return err
		}
		log.Info("This member's rows were sealed again under the fleet's key")
		return finishSealing(db, log, now)
	}
	if err := db.Where("key = ?", sealCheckKey).Delete(&models.Setting{}).Error; err != nil {
		return err
	}
	return finishSealing(db, log, now)
}

// envelopeSource names the record key column of each table whose secrets travel in replicated records.
var envelopeSource = map[string]struct{ kind, keyColumn string }{
	"nodes":         {sealed.KindNode, "mac_address"},
	"clusters":      {sealed.KindCluster, "name"},
	"join_requests": {sealed.KindJoin, "poll_hash"},
}

// convertEnvelopes opens the values stored as the fleet's envelopes and writes them back sealed with the local key
// (toLocal) or as plain text. A value it cannot open is left as it is and counted.
func convertEnvelopes(db *gorm.DB, toLocal bool) (converted, left int, err error) {
	mode := envelopesToPlain
	if toLocal {
		mode = envelopesToLocal
	}
	return rewriteEnvelopes(db, mode)
}

// resealEnvelopes writes the values stored as the fleet's envelopes again under the fleet's current key, so that an older
// key can be dropped.
func resealEnvelopes(db *gorm.DB) (converted, left int, err error) {
	return rewriteEnvelopes(db, envelopesToCurrentKey)
}

type envelopeMode int

const (
	envelopesToPlain envelopeMode = iota
	envelopesToLocal
	envelopesToCurrentKey
)

func rewriteEnvelopes(db *gorm.DB, mode envelopeMode) (converted, left int, err error) {
	if mode == envelopesToLocal && !sealed.Active() {
		return 0, 0, nil // no local key yet: they stay envelopes, which are not plain text
	}
	for _, c := range sealedColumns {
		src := envelopeSource[c.table]
		var rows []struct {
			ID uint
			K  string
			V  string
		}
		q := fmt.Sprintf("SELECT id, %s AS k, %s AS v FROM %s WHERE %s", src.keyColumn, c.column, c.table, valueCond(c.column, kindEnvelope))
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			return converted, left, err
		}
		for _, r := range rows {
			key := r.K
			if c.table == "nodes" {
				key = models.CanonicalMAC(key)
			}
			value, oerr := sealed.OpenRecord(src.kind, c.column, key, r.V)
			switch {
			case oerr != nil:
			case mode == envelopesToLocal:
				value, oerr = sealed.Seal(c.table, c.column, r.ID, value)
			case mode == envelopesToCurrentKey:
				value, oerr = sealed.SealRecord(src.kind, c.column, key, value)
			}
			if oerr != nil {
				left++
				continue
			}
			up := fmt.Sprintf("UPDATE %s SET %s = ? WHERE id = ?", c.table, c.column)
			if err := db.Exec(up, value, r.ID).Error; err != nil {
				return converted, left, err
			}
			converted++
		}
	}
	return converted, left, nil
}

// sealPass is the sealing pass; a variable so a test can make it fail.
var sealPass = sealStored

// sealStored seals every plain value in the sealed columns, in one transaction. Writing goes around the model hooks
// on purpose: the rows are updated one column at a time.
func sealStored(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		return rewriteColumns(tx, kindPlain, func(c sealedColumn, id uint, v string) (string, error) {
			return sealed.Seal(c.table, c.column, id, v)
		})
	})
}

// rewriteColumns walks the non-empty values of the given kind in every sealed column and writes back what fn
// returns for each.
func rewriteColumns(tx *gorm.DB, k valueKind, fn func(c sealedColumn, id uint, v string) (string, error)) error {
	for _, c := range sealedColumns {
		var rows []struct {
			ID uint
			V  string
		}
		q := fmt.Sprintf("SELECT id, %s AS v FROM %s WHERE %s", c.column, c.table, valueCond(c.column, k))
		if err := tx.Raw(q).Scan(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			nv, err := fn(c, r.ID, r.V)
			if err != nil {
				return fmt.Errorf("%s.%s row %d: %w", c.table, c.column, r.ID, err)
			}
			up := fmt.Sprintf("UPDATE %s SET %s = ? WHERE id = ?", c.table, c.column)
			if err := tx.Exec(up, nv, r.ID).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// removeOldCopies deletes the databases copies made before sealing once they are older than sealCopyKeep.
func removeOldCopies(dataDir string, now time.Time, log logger.Interface) {
	files, _ := filepath.Glob(filepath.Join(dataDir, "backups", sealCopyPrefix+"-*.db"))
	for _, f := range files {
		info, err := os.Lstat(f)
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < sealCopyKeep {
			continue
		}
		if err := os.Remove(f); err == nil {
			log.WithField("copy", f).Info("Removed an old database copy that held secrets in plain text")
		}
	}
}

// deleteCopies removes every database copy made before sealing, and says how many.
func deleteCopies(dataDir string) (int, error) {
	files, err := filepath.Glob(filepath.Join(dataDir, "backups", sealCopyPrefix+"-*.db"))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// unsealStored writes every sealed value back as plain text, using the key at keyPath, and clears the marker.
func unsealStored(db *gorm.DB, keyPath string) (int, error) {
	if _, err := os.Stat(keyPath); err != nil {
		return 0, fmt.Errorf("the key %s cannot be read: %w", keyPath, err)
	}
	box, err := services.NewSecretBox(keyPath)
	if err != nil {
		return 0, err
	}
	sealed.Use(box)
	defer sealed.Use(nil)
	count := 0
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := rewriteColumns(tx, kindLocal, func(c sealedColumn, id uint, v string) (string, error) {
			count++
			return sealed.Open(c.table, c.column, id, v)
		}); err != nil {
			return err
		}
		opened, left, err := convertEnvelopes(tx, false)
		if err != nil {
			return err
		}
		if left > 0 {
			return fmt.Errorf("%d values are sealed for the fleet and cannot be opened here: unseal on a node whose fleet.secret_file is the fleet's", left)
		}
		count += opened
		return dropSealSettings(tx)
	})
	return count, err
}

// resetSealed is the deliberate way out when the key is lost: it blanks every sealed secret (keeping every row),
// clears the marker and moves any old key file aside, so the next start makes a new key. Nodes must be enrolled
// again afterwards.
func resetSealed(db *gorm.DB, keyPath string, now time.Time) (int, error) {
	count := 0
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := rewriteColumns(tx, kindSealed, func(sealedColumn, uint, string) (string, error) {
			count++
			return "", nil
		}); err != nil {
			return err
		}
		return dropSealSettings(tx)
	})
	if err != nil {
		return 0, err
	}
	if _, serr := os.Stat(keyPath); serr == nil {
		aside := keyPath + ".lost-" + strings.ReplaceAll(now.UTC().Format("20060102T150405Z"), ":", "")
		if err := os.Rename(keyPath, aside); err != nil {
			return count, fmt.Errorf("move the old key aside: %w", err)
		}
	}
	return count, nil
}

// ensureSealCheck stores the known value sealed with the key, once.
func ensureSealCheck(db *gorm.DB) error {
	var n int64
	if err := db.Model(&models.Setting{}).Where("key = ?", sealCheckKey).Count(&n).Error; err != nil || n > 0 {
		return err
	}
	v, err := sealed.Seal("settings", sealCheckKey, 1, "key-check")
	if err != nil {
		return err
	}
	return db.Create(&models.Setting{Key: sealCheckKey, Value: v}).Error
}

// verifySealKey refuses a key file that is present but is not the one the database was sealed with. It opens the
// small known check value; a database sealed before the check existed has every sealed value opened instead. A single
// damaged row does not stop the start (that is flagged when read), a wrong key does.
func verifySealKey(db *gorm.DB, keyPath string) error {
	wrong := fmt.Errorf("the key file %s does not match this database: the secrets in it were sealed with another key. Put the right key file back (from your backup of it), or, if it is gone for good, run `pi secrets reset --i-understand`, which keeps every row but blanks the sealed secrets so each node must be enrolled again", keyPath)
	var s models.Setting
	err := db.Where("key = ?", sealCheckKey).Limit(1).Find(&s).Error
	if err != nil {
		return fmt.Errorf("read the key check: %w", err)
	}
	if s.Key != "" {
		if _, oerr := sealed.Open("settings", sealCheckKey, 1, s.Value); oerr != nil {
			return wrong
		}
		return nil
	}
	failed := 0
	if err := rewriteColumns(db, kindLocal, func(c sealedColumn, id uint, v string) (string, error) {
		if _, oerr := sealed.Open(c.table, c.column, id, v); oerr != nil {
			failed++
		}
		return v, nil
	}); err != nil {
		return err
	}
	if failed > 0 {
		return wrong
	}
	return nil
}

// rememberPendingCopy records the copy taken for a pass that has not finished.
func rememberPendingCopy(db *gorm.DB, path string) error {
	if err := db.Where("key = ?", sealCopyPendingKey).Delete(&models.Setting{}).Error; err != nil {
		return err
	}
	return db.Create(&models.Setting{Key: sealCopyPendingKey, Value: path}).Error
}

// pendingCopy returns the copy of a pass that failed before, if it is still there.
func pendingCopy(db *gorm.DB) (string, error) {
	var s models.Setting
	if err := db.Where("key = ?", sealCopyPendingKey).Limit(1).Find(&s).Error; err != nil {
		return "", err
	}
	if s.Value == "" {
		return "", errors.New("no pending copy")
	}
	if info, err := os.Lstat(s.Value); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("the pending copy is gone")
	}
	return s.Value, nil
}

// runCopyExpiry removes expired plain-text copies once a day while the controller runs, until ctx ends.
func runCopyExpiry(ctx context.Context, dataDir string, log logger.Interface) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			removeOldCopies(dataDir, now, log)
		}
	}
}

// dropSealSettings removes the marker, the key check and the pending-copy note: after unseal or reset nothing is
// sealed any more, so none of them may outlive the key they describe.
func dropSealSettings(tx *gorm.DB) error {
	return tx.Where("key IN ?", []string{sealedMarkerKey, sealCheckKey, sealCopyPendingKey}).Delete(&models.Setting{}).Error
}

// sealingActive says whether this member seals stored values with a key of its own.
func sealingActive() bool { return sealed.Active() }
